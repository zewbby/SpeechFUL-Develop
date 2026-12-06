-- +goose Up
-- +goose StatementBegin
-- Comment acceptance enforces a 128 live-task budget per account. Counting it
-- from c_comments.tasks JOIN c_comments.attempts scans every retained attempt
-- each time (603k rows on the load database), so the count is maintained in a
-- per-account row instead.
--
-- Live is exactly: task.owner_visible AND the latest attempt version is
-- ACCEPTED or FAILED. Tasks are always created visible and guarded against
-- false->true, attempts cannot be deleted, and retries insert a new version
-- only after a FAILED latest version (still live), so the counter changes at:
--   attempts INSERT version=1 on a visible task      +1
--   attempts ACCEPTED -> PUBLISHED on a visible task -1
--   tasks owner_visible true -> false                -1 when latest is live
-- Everything runs in the writer's transaction and rolls back with it.
CREATE TABLE c_comments.owner_live_counts (
    owner_account_id uuid PRIMARY KEY REFERENCES c_auth.accounts(account_id),
    live_count integer NOT NULL DEFAULT 0 CHECK(live_count>=0)
);
REVOKE ALL ON c_comments.owner_live_counts FROM PUBLIC;

-- Backfill from the canonical definition so the budget survives the cutover.
INSERT INTO c_comments.owner_live_counts(owner_account_id,live_count)
SELECT t.owner_account_id,count(*) FROM c_comments.tasks t JOIN c_comments.attempts x USING(task_id)
WHERE t.owner_visible
 AND x.version=(SELECT max(version) FROM c_comments.attempts WHERE task_id=t.task_id)
 AND x.state IN ('ACCEPTED','FAILED')
GROUP BY t.owner_account_id;

-- Trigger-only SECURITY DEFINER functions: the runtime role needs SELECT on
-- the counter but must never write it. The fixed empty search_path keeps the
-- definer body independent of caller-controlled schemas.
CREATE FUNCTION c_comments.maintain_owner_live_count() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE visible boolean; owner uuid;
BEGIN
 IF TG_TABLE_NAME='attempts' THEN
  IF TG_OP='INSERT' THEN
   IF NEW.version<>1 THEN RETURN NULL; END IF;
   SELECT t.owner_visible,t.owner_account_id INTO visible,owner FROM c_comments.tasks t WHERE t.task_id=NEW.task_id;
   IF visible THEN
    INSERT INTO c_comments.owner_live_counts AS c(owner_account_id,live_count) VALUES(owner,1)
    ON CONFLICT(owner_account_id) DO UPDATE SET live_count=c.live_count+1;
   END IF;
  ELSIF OLD.state='ACCEPTED' AND NEW.state='PUBLISHED' THEN
   SELECT t.owner_visible,t.owner_account_id INTO visible,owner FROM c_comments.tasks t WHERE t.task_id=NEW.task_id;
   IF visible THEN
    UPDATE c_comments.owner_live_counts SET live_count=live_count-1 WHERE owner_account_id=owner;
   END IF;
  END IF;
 ELSE
  IF OLD.owner_visible AND NOT NEW.owner_visible AND EXISTS(
   SELECT 1 FROM c_comments.attempts x WHERE x.task_id=NEW.task_id AND x.state IN ('ACCEPTED','FAILED')
   AND x.version=(SELECT max(version) FROM c_comments.attempts WHERE task_id=NEW.task_id)) THEN
   UPDATE c_comments.owner_live_counts SET live_count=live_count-1 WHERE owner_account_id=NEW.owner_account_id;
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER comment_live_count_attempt AFTER INSERT OR UPDATE OF state ON c_comments.attempts
 FOR EACH ROW EXECUTE FUNCTION c_comments.maintain_owner_live_count();
CREATE TRIGGER comment_live_count_task AFTER UPDATE OF owner_visible ON c_comments.tasks
 FOR EACH ROW EXECUTE FUNCTION c_comments.maintain_owner_live_count();
REVOKE ALL ON FUNCTION c_comments.maintain_owner_live_count() FROM PUBLIC;

DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM pg_roles WHERE rolname='hnuhole_c_runtime') THEN
  GRANT SELECT ON c_comments.owner_live_counts TO hnuhole_c_runtime;
 END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- Forward-only: dropping the counter would silently restore the whole-table
-- live-count scan behind the acceptance budget.
DO $$ BEGIN RAISE EXCEPTION 'comment live counts require forward repair; Down is forbidden'; END $$;
-- +goose StatementEnd
