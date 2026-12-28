-- +goose Up
-- Phase-three review rework:
-- 1) Keep the seeded v1 index registry metadata synchronized with the runtime
--    legacy vector settings whenever configure_post_search_vectors changes
--    them (or re-runs with the same values but a stale v1 row).
-- 2) Make OCR manual correction cancel queued/in-flight reprocess tasks and
--    make OCR commits conditional on the worker lease/attempt token, returning
--    the document upsert result instead of the final task-delete result.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION c_posts.configure_post_search_vectors(p_format_version text, p_embedding_model text, p_dimension integer, p_max_code_points integer)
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
        UPDATE c_posts.post_search_index_versions
           SET embedding_model=p_embedding_model, dimension=p_dimension,
               format_version=p_format_version, max_code_points=p_max_code_points, updated_at=now()
         WHERE version='v1'
           AND (embedding_model,dimension,format_version,max_code_points)
               IS DISTINCT FROM (p_embedding_model,p_dimension,p_format_version,p_max_code_points);
        RETURN false;
    END IF;
    UPDATE c_posts.post_search_vector_settings
       SET format_version=p_format_version,embedding_model=p_embedding_model,dimension=p_dimension,
           max_code_points=p_max_code_points,configured=true,updated_at=now()
     WHERE singleton;
    UPDATE c_posts.post_search_index_versions
       SET embedding_model=p_embedding_model, dimension=p_dimension,
           format_version=p_format_version, max_code_points=p_max_code_points, updated_at=now()
     WHERE version='v1';
    IF NOT EXISTS(SELECT 1 FROM c_posts.post_search_index_versions WHERE version='v1') THEN
        INSERT INTO c_posts.post_search_index_versions(version,embedding_model,dimension,format_version,max_code_points,description,state,created_by,activated_at)
        VALUES('v1',p_embedding_model,p_dimension,p_format_version,p_max_code_points,
            'legacy phase-one/phase-two active index','active','00000000-0000-0000-0000-000000000000'::uuid,now());
    END IF;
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

UPDATE c_posts.post_search_index_versions v
   SET embedding_model=s.embedding_model, dimension=s.dimension,
       format_version=s.format_version, max_code_points=s.max_code_points, updated_at=now()
  FROM c_posts.post_search_vector_settings s
 WHERE v.version='v1' AND s.singleton;

CREATE OR REPLACE FUNCTION c_posts.correct_post_search_ocr(
    target_post uuid, target_content_version uuid, corrected_text text, target_actor uuid
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE normalized text; updated boolean := false;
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
    WHERE post_id = target_post AND content_version_id = target_content_version
    RETURNING true INTO updated;
    IF updated IS NOT TRUE THEN
        RETURN false;
    END IF;
    -- Manual correction wins over any queued/in-flight reprocess task for the
    -- same source; a worker that still holds an old lease can no longer commit.
    DELETE FROM c_posts.post_search_ocr_tasks
     WHERE post_id = target_post AND content_version_id = target_content_version;
    RETURN true;
END
$$;

DROP FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text);

CREATE FUNCTION c_posts.commit_post_search_ocr(
    target_post uuid, target_content_version uuid, target_ocr_version text,
    target_digest bytea, extracted_text text, ocr_engine text, ocr_language text,
    target_lease_owner text, target_attempts integer
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE normalized text; committed boolean := false;
BEGIN
    IF extracted_text IS NULL OR char_length(extracted_text) > 20000
       OR target_ocr_version IS NULL OR char_length(target_ocr_version) NOT BETWEEN 1 AND 64
       OR target_lease_owner IS NULL OR target_lease_owner = ''
       OR target_attempts IS NULL OR target_attempts < 1 THEN
        RETURN false;
    END IF;
    -- Only the current processing lease/attempt token may write the document.
    IF NOT EXISTS (
        SELECT 1 FROM c_posts.post_search_ocr_tasks
        WHERE post_id = target_post AND content_version_id = target_content_version
          AND ocr_version = target_ocr_version AND state = 'processing'
          AND lease_owner = target_lease_owner AND attempts = target_attempts
    ) THEN
        RETURN false;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM c_posts.current_post_search_ocr_sources(target_post) s
        WHERE s.content_version_id = target_content_version AND s.source_digest = target_digest
    ) THEN
        DELETE FROM c_posts.post_search_ocr_tasks
        WHERE post_id = target_post AND content_version_id = target_content_version
          AND ocr_version = target_ocr_version AND state = 'processing'
          AND lease_owner = target_lease_owner AND attempts = target_attempts;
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
        engine=EXCLUDED.engine, language=EXCLUDED.language, updated_at=now()
    RETURNING true INTO committed;
    DELETE FROM c_posts.post_search_ocr_tasks
    WHERE post_id = target_post AND content_version_id = target_content_version
      AND ocr_version = target_ocr_version AND state = 'processing'
      AND lease_owner = target_lease_owner AND attempts = target_attempts;
    RETURN committed IS TRUE;
END
$$;

REVOKE ALL ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer) FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer) FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT EXECUTE ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer) TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-three rework; keep v1 sync and OCR lease/correction state until reviewed retirement'; END $$;
-- +goose StatementEnd
