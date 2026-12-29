-- +goose Up
-- Phase-three comment/reply search projection. Only published comments on
-- currently published, non-hidden, non-erased posts are indexed. Comment
-- visibility (task deleted/moderation_hidden, root floor visibility, post and
-- author blocks, viewer hidden posts) is rechecked in the final transaction;
-- this projection keeps search candidates synchronized and invalidates on
-- delete/hide/retire lifecycle changes.
-- +goose StatementBegin
CREATE TABLE c_posts.post_search_comment_documents (
    comment_id uuid PRIMARY KEY,
    post_id uuid NOT NULL,
    root_comment_id uuid,
    channel_id uuid NOT NULL,
    published_at timestamptz NOT NULL,
    author_account_id uuid NOT NULL,
    author_identity_id uuid NOT NULL,
    body_norm text COLLATE "C" NOT NULL,
    search_key text COLLATE "C" NOT NULL
);
CREATE INDEX post_search_comment_documents_search_key_idx ON c_posts.post_search_comment_documents USING gin(search_key public.gin_trgm_ops);
CREATE INDEX post_search_comment_documents_post_idx ON c_posts.post_search_comment_documents(post_id, published_at DESC, comment_id DESC);
CREATE INDEX post_search_comment_documents_channel_idx ON c_posts.post_search_comment_documents(channel_id, published_at DESC, comment_id DESC);
CREATE INDEX post_search_comment_documents_published_idx ON c_posts.post_search_comment_documents(published_at DESC, comment_id DESC);

CREATE TABLE c_posts.post_search_comment_document_state (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    ready boolean NOT NULL,
    last_comment_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000'
);
INSERT INTO c_posts.post_search_comment_document_state(singleton,ready)
VALUES(true, NOT EXISTS(SELECT 1 FROM c_comments.tasks));

CREATE FUNCTION c_posts.current_post_search_comment_documents(selected uuid DEFAULT NULL)
RETURNS SETOF c_posts.post_search_comment_documents LANGUAGE plpgsql STABLE SET search_path=pg_catalog AS $$
DECLARE source_sql constant text := $source$
SELECT t.comment_id, t.post_id, t.root_comment_id, p.channel_id,
       COALESCE(a.terminal_at, a.accepted_at) AS published_at,
       t.owner_account_id, t.identity_id,
       w.body_norm,
       encode(convert_to(w.body_norm, 'UTF8'), 'hex') COLLATE "C" AS search_key
FROM c_comments.tasks t
JOIN c_comments.attempts a ON a.task_id = t.task_id AND a.state = 'PUBLISHED'
JOIN c_posts.posts p ON p.post_id = t.post_id
JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
JOIN c_posts.attempt_contents x ON x.task_id = pt.task_id AND x.version = p.published_attempt_version
CROSS JOIN LATERAL (
    SELECT lower(a.body COLLATE pg_catalog."und-x-icu") COLLATE "C" AS body_norm
) w
WHERE p.visibility = 'PUBLISHED' AND NOT p.moderation_hidden AND x.erased_at IS NULL
  AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean, false)
  AND (t.root_comment_id IS NULL OR EXISTS(
      SELECT 1 FROM c_comments.tasks root
      WHERE root.comment_id = t.root_comment_id
        AND root.deleted_at IS NULL AND NOT COALESCE((to_jsonb(root)->>'moderation_hidden')::boolean, false)))
$source$;
BEGIN
    IF selected IS NULL THEN RETURN QUERY EXECUTE source_sql;
    ELSE RETURN QUERY EXECUTE source_sql || ' AND t.comment_id=$1' USING selected;
    END IF;
END
$$;

CREATE FUNCTION c_posts.refresh_post_search_comment_document(selected uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    PERFORM 1 FROM c_comments.tasks WHERE comment_id=selected FOR NO KEY UPDATE;
    INSERT INTO c_posts.post_search_comment_documents
        SELECT * FROM c_posts.current_post_search_comment_documents(selected)
    ON CONFLICT(comment_id) DO UPDATE SET
        post_id=EXCLUDED.post_id, root_comment_id=EXCLUDED.root_comment_id,
        channel_id=EXCLUDED.channel_id, published_at=EXCLUDED.published_at,
        author_account_id=EXCLUDED.author_account_id, author_identity_id=EXCLUDED.author_identity_id,
        body_norm=EXCLUDED.body_norm, search_key=EXCLUDED.search_key
    WHERE (post_search_comment_documents.post_id, post_search_comment_documents.root_comment_id,
           post_search_comment_documents.channel_id, post_search_comment_documents.published_at,
           post_search_comment_documents.author_account_id, post_search_comment_documents.author_identity_id,
           post_search_comment_documents.body_norm, post_search_comment_documents.search_key)
       IS DISTINCT FROM
          (EXCLUDED.post_id, EXCLUDED.root_comment_id, EXCLUDED.channel_id, EXCLUDED.published_at,
           EXCLUDED.author_account_id, EXCLUDED.author_identity_id, EXCLUDED.body_norm, EXCLUDED.search_key);
    IF NOT FOUND THEN
        DELETE FROM c_posts.post_search_comment_documents d WHERE d.comment_id=selected
          AND NOT EXISTS (SELECT 1 FROM c_posts.current_post_search_comment_documents(selected));
    END IF;
END
$$;

CREATE FUNCTION c_posts.refresh_post_search_comment_documents_for_post(selected_post uuid) RETURNS void
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE selected uuid;
BEGIN
    FOR selected IN SELECT comment_id FROM c_comments.tasks WHERE post_id=selected_post ORDER BY comment_id LOOP
        PERFORM c_posts.refresh_post_search_comment_document(selected);
    END LOOP;
END
$$;

CREATE FUNCTION c_posts.sync_post_search_comment_document() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE selected uuid;
DECLARE affected_post uuid;
BEGIN
    IF TG_TABLE_NAME='tasks' THEN
        IF TG_OP='UPDATE' AND
           (NEW.deleted_at, COALESCE((to_jsonb(NEW)->>'moderation_hidden')::boolean, false))
           IS NOT DISTINCT FROM
           (OLD.deleted_at, COALESCE((to_jsonb(OLD)->>'moderation_hidden')::boolean, false)) THEN
            RETURN NULL;
        END IF;
        IF NEW.root_comment_id IS NULL THEN
            PERFORM c_posts.refresh_post_search_comment_document(NEW.comment_id);
            FOR selected IN SELECT comment_id FROM c_comments.tasks
                WHERE post_id=NEW.post_id AND root_comment_id=NEW.comment_id ORDER BY comment_id LOOP
                PERFORM c_posts.refresh_post_search_comment_document(selected);
            END LOOP;
        ELSE
            PERFORM c_posts.refresh_post_search_comment_document(NEW.comment_id);
        END IF;
    ELSIF TG_TABLE_NAME='attempts' THEN
        SELECT t.comment_id INTO selected FROM c_comments.tasks t WHERE t.task_id=NEW.task_id;
        IF selected IS NOT NULL THEN
            PERFORM c_posts.refresh_post_search_comment_document(selected);
        END IF;
    ELSIF TG_TABLE_NAME='posts' THEN
        PERFORM c_posts.refresh_post_search_comment_documents_for_post(NEW.post_id);
    ELSIF TG_TABLE_NAME='attempt_contents' THEN
        SELECT p.post_id INTO affected_post FROM c_posts.publication_tasks pt
        JOIN c_posts.posts p ON p.post_id=pt.post_id AND p.published_attempt_version=NEW.version
        WHERE pt.task_id=NEW.task_id;
        IF affected_post IS NOT NULL THEN
            PERFORM c_posts.refresh_post_search_comment_documents_for_post(affected_post);
        END IF;
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER post_search_comment_task AFTER UPDATE OF deleted_at, moderation_hidden ON c_comments.tasks
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_comment_document();
CREATE TRIGGER post_search_comment_attempt AFTER INSERT OR UPDATE OF state, body, terminal_at, accepted_at ON c_comments.attempts
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_comment_document();
CREATE TRIGGER post_search_comment_post AFTER UPDATE OF visibility, moderation_hidden, published_attempt_version ON c_posts.posts
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_comment_document();
CREATE TRIGGER post_search_comment_post_content AFTER UPDATE OF erased_at ON c_posts.attempt_contents
    FOR EACH ROW EXECUTE FUNCTION c_posts.sync_post_search_comment_document();

CREATE FUNCTION c_posts.backfill_post_search_comment_documents(batch_size integer DEFAULT 1000) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE last_id uuid; selected uuid; processed integer := 0; complete boolean;
BEGIN
    IF batch_size NOT BETWEEN 1 AND 10000 OR batch_size IS NULL THEN RAISE EXCEPTION 'invalid comment search backfill batch'; END IF;
    SELECT last_comment_id,ready INTO STRICT last_id,complete FROM c_posts.post_search_comment_document_state WHERE singleton FOR UPDATE;
    IF complete THEN RETURN 0; END IF;
    FOR selected IN SELECT comment_id FROM c_comments.tasks WHERE comment_id>last_id ORDER BY comment_id LIMIT batch_size LOOP
        PERFORM 1 FROM c_comments.tasks WHERE comment_id=selected FOR NO KEY UPDATE SKIP LOCKED;
        IF NOT FOUND THEN
            IF processed=0 THEN RETURN -1; ELSE EXIT; END IF;
        END IF;
        PERFORM c_posts.refresh_post_search_comment_document(selected);
        last_id := selected;
        processed := processed+1;
    END LOOP;
    SELECT NOT EXISTS(SELECT 1 FROM c_comments.tasks WHERE comment_id>last_id) INTO complete;
    UPDATE c_posts.post_search_comment_document_state SET last_comment_id=last_id, ready=complete WHERE singleton;
    RETURN processed;
END
$$;

CREATE FUNCTION c_posts.reset_post_search_comment_document_state() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    UPDATE c_posts.post_search_comment_document_state
    SET ready=false, last_comment_id='00000000-0000-0000-0000-000000000000' WHERE singleton;
END
$$;

REVOKE ALL ON c_posts.post_search_comment_documents,c_posts.post_search_comment_document_state FROM PUBLIC;
REVOKE ALL ON FUNCTION c_posts.current_post_search_comment_documents(uuid),
    c_posts.refresh_post_search_comment_document(uuid),
    c_posts.refresh_post_search_comment_documents_for_post(uuid),
    c_posts.sync_post_search_comment_document(),
    c_posts.backfill_post_search_comment_documents(integer),
    c_posts.reset_post_search_comment_document_state() FROM PUBLIC;
DO $$
DECLARE role_name text;
BEGIN
    FOREACH role_name IN ARRAY ARRAY['hnuhole_c_runtime','hnuhole_c_recovery','hnuhole_business'] LOOP
        IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname=role_name) THEN
            EXECUTE format('REVOKE ALL ON c_posts.post_search_comment_documents,c_posts.post_search_comment_document_state FROM %I', role_name);
            EXECUTE format('REVOKE ALL ON FUNCTION c_posts.current_post_search_comment_documents(uuid),c_posts.refresh_post_search_comment_document(uuid),c_posts.refresh_post_search_comment_documents_for_post(uuid),c_posts.sync_post_search_comment_document(),c_posts.backfill_post_search_comment_documents(integer),c_posts.reset_post_search_comment_document_state() FROM %I', role_name);
        END IF;
    END LOOP;
END $$;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
        GRANT SELECT ON c_posts.post_search_comment_documents,c_posts.post_search_comment_document_state TO hnuhole_c_runtime;
        GRANT EXECUTE ON FUNCTION c_posts.backfill_post_search_comment_documents(integer),
            c_posts.reset_post_search_comment_document_state() TO hnuhole_c_runtime;
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'disable phase-three comment search; keep synchronized comment projection until reviewed retirement'; END $$;
-- +goose StatementEnd
