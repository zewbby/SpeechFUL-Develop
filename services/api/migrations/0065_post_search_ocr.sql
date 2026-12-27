-- +goose Up
-- Phase-three image OCR text search. Only current visible selected images of
-- published posts may have OCR documents/tasks. Triggers invalidate documents
-- and pending tasks synchronously when images are removed, erased, hidden or
-- their post becomes invisible. OCR text never leaves the database except
-- through bounded authenticated search/debug/admin endpoints.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_ocr_documents (
    post_id uuid NOT NULL REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_version_id uuid NOT NULL,
    ocr_version text NOT NULL CHECK (length(ocr_version) BETWEEN 1 AND 64),
    source_kind text NOT NULL CHECK (source_kind IN ('images','post_edit_media')),
    source_digest bytea NOT NULL CHECK (octet_length(source_digest)=32),
    ocr_text text NOT NULL CHECK (length(ocr_text)<=20000),
    text_content text NOT NULL CHECK (length(text_content)<=20000),
    body_norm text COLLATE "C" NOT NULL,
    search_key text COLLATE "C" NOT NULL,
    manually_corrected boolean NOT NULL DEFAULT false,
    corrected_by uuid,
    corrected_at timestamptz,
    engine text NOT NULL DEFAULT '' CHECK (length(engine)<=128),
    language text NOT NULL DEFAULT '' CHECK (length(language)<=64),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (post_id, content_version_id)
);
CREATE INDEX post_search_ocr_documents_search_key_idx ON c_posts.post_search_ocr_documents USING gin(search_key public.gin_trgm_ops);
CREATE INDEX post_search_ocr_documents_post_idx ON c_posts.post_search_ocr_documents(post_id);

CREATE TABLE c_posts.post_search_ocr_tasks (
    post_id uuid NOT NULL REFERENCES c_posts.posts(post_id) ON DELETE CASCADE,
    content_version_id uuid NOT NULL,
    ocr_version text NOT NULL CHECK (length(ocr_version) BETWEEN 1 AND 64),
    source_kind text NOT NULL CHECK (source_kind IN ('images','post_edit_media')),
    source_digest bytea NOT NULL CHECK (octet_length(source_digest)=32),
    state text NOT NULL CHECK (state IN ('pending','processing','retry','dead')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    available_at timestamptz NOT NULL DEFAULT now(),
    lease_owner text,
    lease_expires_at timestamptz,
    last_error text NOT NULL DEFAULT '' CHECK (length(last_error)<=512),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (post_id, content_version_id, ocr_version)
);
CREATE INDEX post_search_ocr_tasks_claim_idx ON c_posts.post_search_ocr_tasks(state, available_at, post_id, content_version_id);
CREATE INDEX post_search_ocr_tasks_lease_idx ON c_posts.post_search_ocr_tasks(state, lease_expires_at);

CREATE TABLE c_posts.post_search_ocr_backfill_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    last_post_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    ready boolean NOT NULL DEFAULT false
);
INSERT INTO c_posts.post_search_ocr_backfill_state(singleton,last_post_id,ready)
VALUES(true,'00000000-0000-0000-0000-000000000000', NOT EXISTS(SELECT 1 FROM c_posts.posts));

-- Current selected/visible image sources for one post. Original images are
-- selected by position unless edited_image_ids overrides the ordered set.
CREATE FUNCTION c_posts.current_post_search_ocr_sources(selected_post uuid)
RETURNS TABLE(post_id uuid, content_version_id uuid, source_digest bytea, source_kind text)
LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
WITH post AS (
    SELECT p.post_id, p.published_attempt_version, p.edited_image_ids, pt.task_id,
           COALESCE((to_jsonb(x)->>'image_count')::int, 0) AS image_count
    FROM c_posts.posts p
    JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
    JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
    WHERE p.post_id = selected_post AND p.visibility = 'PUBLISHED'
      AND NOT p.moderation_hidden AND x.erased_at IS NULL
)
SELECT post.post_id, i.content_version_id, i.digest, 'images'::text
FROM post
JOIN c_posts.images i ON i.task_id = post.task_id AND i.version = post.published_attempt_version
WHERE i.erased_at IS NULL AND i.verified_at IS NOT NULL AND i.payload IS NOT NULL
  AND ((post.edited_image_ids IS NULL AND i.position < post.image_count)
       OR (post.edited_image_ids IS NOT NULL AND i.content_version_id = ANY(post.edited_image_ids)))
UNION ALL
SELECT post.post_id, m.content_version_id, m.digest, 'post_edit_media'::text
FROM post
JOIN c_posts.post_edit_media m ON m.post_id = post.post_id
WHERE post.edited_image_ids IS NOT NULL AND m.command_digest IS NULL
  AND m.content_version_id = ANY(post.edited_image_ids)
$$;

CREATE FUNCTION c_posts.refresh_post_search_ocr_for_post(selected_post uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE src record;
BEGIN
    DELETE FROM c_posts.post_search_ocr_documents d
    WHERE d.post_id = selected_post
      AND NOT EXISTS (
          SELECT 1 FROM c_posts.current_post_search_ocr_sources(selected_post) s
          WHERE s.content_version_id = d.content_version_id AND s.source_digest = d.source_digest
      );
    DELETE FROM c_posts.post_search_ocr_tasks t
    WHERE t.post_id = selected_post
      AND NOT EXISTS (
          SELECT 1 FROM c_posts.current_post_search_ocr_sources(selected_post) s
          WHERE s.content_version_id = t.content_version_id AND s.source_digest = t.source_digest
      );
    FOR src IN SELECT * FROM c_posts.current_post_search_ocr_sources(selected_post) LOOP
        IF NOT EXISTS (
            SELECT 1 FROM c_posts.post_search_ocr_documents d
            WHERE d.post_id = selected_post AND d.content_version_id = src.content_version_id
              AND d.source_digest = src.source_digest
        ) THEN
            INSERT INTO c_posts.post_search_ocr_tasks(post_id, content_version_id, ocr_version,
                source_kind, source_digest, state, attempts, available_at, created_at, updated_at)
            VALUES(selected_post, src.content_version_id, 'v1', src.source_kind, src.source_digest,
                'pending', 0, now(), now(), now())
            ON CONFLICT(post_id, content_version_id, ocr_version) DO NOTHING;
        END IF;
    END LOOP;
END
$$;

CREATE FUNCTION c_posts.sync_post_search_ocr_source() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE affected_post uuid;
BEGIN
    IF TG_TABLE_NAME = 'posts' THEN
        IF TG_OP = 'UPDATE' AND
           (NEW.visibility, NEW.moderation_hidden, NEW.published_attempt_version, NEW.edited_image_ids)
           IS NOT DISTINCT FROM
           (OLD.visibility, OLD.moderation_hidden, OLD.published_attempt_version, OLD.edited_image_ids) THEN
            RETURN NULL;
        END IF;
        PERFORM c_posts.refresh_post_search_ocr_for_post(NEW.post_id);
    ELSIF TG_TABLE_NAME = 'images' THEN
        SELECT post_id INTO affected_post FROM c_posts.publication_tasks WHERE task_id = NEW.task_id;
        IF affected_post IS NOT NULL THEN
            PERFORM c_posts.refresh_post_search_ocr_for_post(affected_post);
        END IF;
    ELSIF TG_TABLE_NAME = 'post_edit_media' THEN
        IF TG_OP = 'DELETE' THEN
            PERFORM c_posts.refresh_post_search_ocr_for_post(OLD.post_id);
        ELSE
            PERFORM c_posts.refresh_post_search_ocr_for_post(NEW.post_id);
        END IF;
    ELSIF TG_TABLE_NAME = 'attempt_contents' THEN
        SELECT p.post_id INTO affected_post FROM c_posts.publication_tasks pt
        JOIN c_posts.posts p ON p.post_id = pt.post_id AND p.published_attempt_version = NEW.version
        WHERE pt.task_id = NEW.task_id;
        IF affected_post IS NOT NULL THEN
            PERFORM c_posts.refresh_post_search_ocr_for_post(affected_post);
        END IF;
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER post_search_ocr_post AFTER UPDATE OF visibility, moderation_hidden, published_attempt_version, edited_image_ids ON c_posts.posts
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_ocr_source();
CREATE TRIGGER post_search_ocr_image AFTER INSERT OR UPDATE OF payload, erased_at, verified_at, digest, content_version_id ON c_posts.images
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_ocr_source();
CREATE TRIGGER post_search_ocr_edit_media AFTER INSERT OR UPDATE OR DELETE ON c_posts.post_edit_media
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_ocr_source();
CREATE TRIGGER post_search_ocr_post_content AFTER UPDATE OF erased_at ON c_posts.attempt_contents
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_ocr_source();

CREATE FUNCTION c_posts.commit_post_search_ocr(
    target_post uuid, target_content_version uuid, target_ocr_version text,
    target_digest bytea, extracted_text text, ocr_engine text, ocr_language text
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE normalized text;
BEGIN
    IF extracted_text IS NULL OR char_length(extracted_text) > 20000 OR target_ocr_version IS NULL OR char_length(target_ocr_version) NOT BETWEEN 1 AND 64 THEN
        RETURN false;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM c_posts.current_post_search_ocr_sources(target_post) s
        WHERE s.content_version_id = target_content_version AND s.source_digest = target_digest
    ) THEN
        DELETE FROM c_posts.post_search_ocr_tasks
        WHERE post_id = target_post AND content_version_id = target_content_version AND ocr_version = target_ocr_version;
        RETURN false;
    END IF;
    normalized := lower(extracted_text COLLATE pg_catalog."und-x-icu") COLLATE "C";
    INSERT INTO c_posts.post_search_ocr_documents(post_id, content_version_id, ocr_version, source_kind,
        source_digest, ocr_text, text_content, body_norm, search_key, manually_corrected, corrected_by, corrected_at,
        engine, language, updated_at)
    SELECT s.post_id, s.content_version_id, target_ocr_version, s.source_kind, s.source_digest,
        extracted_text, extracted_text, normalized,
        encode(convert_to(normalized, 'UTF8'), 'hex') COLLATE "C",
        false, NULL, NULL, COALESCE(ocr_engine,''), COALESCE(ocr_language,''), now()
    FROM c_posts.current_post_search_ocr_sources(target_post) s
    WHERE s.content_version_id = target_content_version AND s.source_digest = target_digest
    ON CONFLICT(post_id, content_version_id) DO UPDATE SET
        ocr_version=EXCLUDED.ocr_version, source_kind=EXCLUDED.source_kind, source_digest=EXCLUDED.source_digest,
        ocr_text=EXCLUDED.ocr_text, text_content=EXCLUDED.text_content, body_norm=EXCLUDED.body_norm,
        search_key=EXCLUDED.search_key, manually_corrected=false, corrected_by=NULL, corrected_at=NULL,
        engine=EXCLUDED.engine, language=EXCLUDED.language, updated_at=now();
    DELETE FROM c_posts.post_search_ocr_tasks
    WHERE post_id = target_post AND content_version_id = target_content_version AND ocr_version = target_ocr_version;
    RETURN FOUND;
END
$$;

CREATE FUNCTION c_posts.correct_post_search_ocr(
    target_post uuid, target_content_version uuid, corrected_text text, target_actor uuid
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE normalized text;
BEGIN
    IF corrected_text IS NULL OR char_length(corrected_text) NOT BETWEEN 1 AND 20000 THEN
        RETURN false;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM c_posts.current_post_search_ocr_sources(target_post) s
        JOIN c_posts.post_search_ocr_documents d ON d.post_id = s.post_id AND d.content_version_id = s.content_version_id
            AND d.source_digest = s.source_digest
        WHERE s.content_version_id = target_content_version
    ) THEN
        RETURN false;
    END IF;
    normalized := lower(corrected_text COLLATE pg_catalog."und-x-icu") COLLATE "C";
    UPDATE c_posts.post_search_ocr_documents
    SET text_content = corrected_text, body_norm = normalized,
        search_key = encode(convert_to(normalized, 'UTF8'), 'hex') COLLATE "C",
        manually_corrected = true, corrected_by = target_actor, corrected_at = now(), updated_at = now()
    WHERE post_id = target_post AND content_version_id = target_content_version;
    RETURN FOUND;
END
$$;

CREATE FUNCTION c_posts.requeue_post_search_ocr(
    target_post uuid, target_content_version uuid, target_ocr_version text
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE src record;
BEGIN
    IF target_ocr_version IS NULL OR char_length(target_ocr_version) NOT BETWEEN 1 AND 64 THEN
        RETURN false;
    END IF;
    SELECT * INTO src FROM c_posts.current_post_search_ocr_sources(target_post) s
    WHERE s.content_version_id = target_content_version LIMIT 1;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    INSERT INTO c_posts.post_search_ocr_tasks(post_id, content_version_id, ocr_version, source_kind,
        source_digest, state, attempts, available_at, lease_owner, lease_expires_at, last_error, created_at, updated_at)
    VALUES(target_post, target_content_version, target_ocr_version, src.source_kind, src.source_digest,
        'pending', 0, now(), NULL, NULL, '', now(), now())
    ON CONFLICT(post_id, content_version_id, ocr_version) DO UPDATE SET
        source_kind=EXCLUDED.source_kind, source_digest=EXCLUDED.source_digest, state='pending',
        attempts=0, available_at=now(), lease_owner=NULL, lease_expires_at=NULL, last_error='', updated_at=now();
    RETURN true;
END
$$;

CREATE FUNCTION c_posts.backfill_post_search_ocr_tasks(batch_size integer DEFAULT 100) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE last_id uuid; selected uuid; processed integer := 0; complete boolean;
BEGIN
    IF batch_size NOT BETWEEN 1 AND 2000 OR batch_size IS NULL THEN RAISE EXCEPTION 'invalid ocr backfill batch'; END IF;
    SELECT last_post_id,ready INTO STRICT last_id,complete FROM c_posts.post_search_ocr_backfill_state WHERE singleton FOR UPDATE;
    IF complete THEN RETURN 0; END IF;
    FOR selected IN SELECT post_id FROM c_posts.posts WHERE post_id>last_id ORDER BY post_id LIMIT batch_size LOOP
        PERFORM c_posts.refresh_post_search_ocr_for_post(selected);
        last_id := selected;
        processed := processed+1;
    END LOOP;
    SELECT NOT EXISTS(SELECT 1 FROM c_posts.posts WHERE post_id>last_id) INTO complete;
    UPDATE c_posts.post_search_ocr_backfill_state SET last_post_id=last_id, ready=complete WHERE singleton;
    RETURN processed;
END
$$;

REVOKE ALL ON c_posts.post_search_ocr_documents,c_posts.post_search_ocr_tasks,c_posts.post_search_ocr_backfill_state FROM PUBLIC;
REVOKE ALL ON FUNCTION c_posts.current_post_search_ocr_sources(uuid),
    c_posts.refresh_post_search_ocr_for_post(uuid), c_posts.sync_post_search_ocr_source(),
    c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text),
    c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),
    c_posts.requeue_post_search_ocr(uuid,uuid,text),
    c_posts.backfill_post_search_ocr_tasks(integer) FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_ocr_documents,c_posts.post_search_ocr_tasks,c_posts.post_search_ocr_backfill_state FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.current_post_search_ocr_sources(uuid),c_posts.refresh_post_search_ocr_for_post(uuid),c_posts.sync_post_search_ocr_source(),c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text),c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),c_posts.requeue_post_search_ocr(uuid,uuid,text),c_posts.backfill_post_search_ocr_tasks(integer) FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT ON c_posts.post_search_ocr_documents,c_posts.post_search_ocr_backfill_state TO hnuhole_c_runtime;
        GRANT SELECT,INSERT,DELETE ON c_posts.post_search_ocr_tasks TO hnuhole_c_runtime;
        GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
            ON c_posts.post_search_ocr_tasks TO hnuhole_c_runtime;
        GRANT EXECUTE ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text),
            c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),
            c_posts.requeue_post_search_ocr(uuid,uuid,text),
            c_posts.backfill_post_search_ocr_tasks(integer) TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-three OCR search; keep OCR state until reviewed retirement'; END $$;
-- +goose StatementEnd
