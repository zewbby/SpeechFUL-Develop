-- Only this invocation's freshly migrated C or V development database.
-- Inspect the real LOGIN roles, rather than assuming an owner fixture proves
-- least privilege. Failure messages are fixed and contain no table row data.
SET authlab.party TO :'party';
DO $$
DECLARE
  party text := current_setting('authlab.party');
  own_schema text;
  runtime_role text;
  recovery_role text;
  audit_role text;
  roles text[];
  relation record;
  privilege text;
  allowed boolean;
  granted boolean;
BEGIN
  IF party NOT IN ('c','v') OR current_database() <> 'hnuhole_' || party THEN
    RAISE EXCEPTION 'privacy audit requires its known disposable database';
  END IF;
  own_schema := party || '_auth';
  runtime_role := 'hnuhole_' || party || '_runtime';
  recovery_role := 'hnuhole_' || party || '_recovery';
  roles := ARRAY[runtime_role,recovery_role];
  IF party='c' THEN roles := array_append(roles,'hnuhole_business'); END IF;
  IF to_regnamespace(CASE party WHEN 'c' THEN 'v_auth' ELSE 'c_auth' END) IS NOT NULL
    OR EXISTS(SELECT 1 FROM pg_roles WHERE rolname LIKE 'hnuhole_' || CASE party WHEN 'c' THEN 'v' ELSE 'c' END || '_%') THEN
    RAISE EXCEPTION 'counterpart schema or credentials share this database cluster';
  END IF;
  FOREACH audit_role IN ARRAY roles LOOP
    IF NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=audit_role AND NOT rolsuper AND NOT rolcreatedb AND NOT rolcreaterole AND NOT rolreplication AND NOT rolbypassrls)
      OR EXISTS(SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.member WHERE r.rolname=audit_role)
      OR has_database_privilege(audit_role,current_database(),'CREATE')
      OR has_database_privilege(audit_role,current_database(),'TEMP') THEN
      RAISE EXCEPTION 'operational role acquired owner, membership, or database creation authority';
    END IF;
    FOR relation IN SELECT oid,nspname FROM pg_namespace WHERE nspname NOT LIKE 'pg_%' AND nspname<>'information_schema' LOOP
      IF has_schema_privilege(audit_role,relation.oid,'CREATE') THEN
        RAISE EXCEPTION 'operational role can create schema objects';
      END IF;
      IF relation.nspname='c_inbox' AND has_schema_privilege(audit_role,relation.oid,'USAGE')<>(audit_role=runtime_role AND party='c') THEN
        RAISE EXCEPTION 'inbox schema privilege mismatch';
      END IF;
    END LOOP;
    FOR relation IN SELECT p.oid FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
      WHERE n.nspname='c_inbox' OR (n.nspname='c_comments' AND p.proname='advance_read_versions')
		OR (n.nspname='c_posts' AND p.proname IN ('advance_feed_read_versions','account_thumbnail_storage','erase_source_thumbnails',
          'refresh_post_search_document','sync_post_search_document','backfill_post_search_documents','validate_post_search_documents','current_post_search_documents','record_thumbnail_cache_erasure',
          'post_search_vector_text','post_search_content_hash','refresh_post_search_embedding_state','sync_post_search_embedding_state',
          'post_search_pinyin','refresh_post_search_alias_document','sync_post_search_alias_document',
          'current_post_search_comment_documents','refresh_post_search_comment_document','refresh_post_search_comment_documents_for_post','sync_post_search_comment_document',
          'current_post_search_ocr_sources','refresh_post_search_ocr_for_post','sync_post_search_ocr_source',
          'refresh_post_search_versioned_embedding_for_version','refresh_post_search_versioned_embedding_state','sync_post_search_versioned_embedding_state')) LOOP
      IF has_function_privilege(audit_role,relation.oid,'EXECUTE') THEN
        RAISE EXCEPTION 'private trigger function acquired operational execute';
      END IF;
    END LOOP;
    FOR relation IN
      SELECT c.oid,n.nspname,c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
      WHERE n.nspname NOT LIKE 'pg_%' AND n.nspname<>'information_schema' AND c.relkind IN ('r','p','v','m','f')
    LOOP
      FOREACH privilege IN ARRAY ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER'] LOOP
        granted := has_table_privilege(audit_role,relation.oid,privilege);
        IF privilege IN ('SELECT','INSERT','UPDATE','REFERENCES') THEN
          granted := granted OR has_any_column_privilege(audit_role,relation.oid,privilege);
        END IF;
        allowed := false;
        IF audit_role=recovery_role AND relation.nspname=own_schema THEN
          allowed := (relation.relname='authorization_gate' AND privilege IN ('SELECT','UPDATE'))
            OR (relation.relname='authorization_gate_audit' AND privilege IN ('SELECT','INSERT'));
        ELSIF audit_role='hnuhole_business' THEN
          allowed := relation.nspname='public' AND relation.relname='channels' AND privilege='SELECT';
        ELSIF audit_role=runtime_role THEN
          allowed := relation.nspname=own_schema AND privilege IN ('SELECT','INSERT','UPDATE','DELETE');
          IF party='c' AND relation.nspname='c_auth' AND relation.relname='password_login_limits' THEN
            allowed := privilege IN ('SELECT','INSERT','UPDATE');
          END IF;
          IF party='v' AND relation.nspname='v_auth' AND relation.relname IN ('captcha_challenges','captcha_proofs') THEN
            allowed := privilege IN ('SELECT','INSERT','DELETE');
          END IF;
          IF party='c' AND relation.nspname='c_recommendation' THEN
            allowed := privilege='SELECT' AND relation.relname IN ('control','accounts','rounds','pages','intents','history');
            allowed := allowed OR (privilege IN ('INSERT','DELETE') AND relation.relname IN ('accounts','rounds','pages','intents','history'));
            IF privilege='UPDATE' AND relation.relname IN ('control','accounts','rounds','pages','history') THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT(a.attname=ANY(CASE relation.relname
                    WHEN 'control' THEN ARRAY['live_rows','live_bytes','live_units','reserved_rows','reserved_bytes','reserved_units','write_debt_bytes','reserved_writes']
                    WHEN 'accounts' THEN ARRAY['epoch','disabled','revision','last_at']
                    WHEN 'rounds' THEN ARRAY['future_rows','future_exposures','future_writes','revision','last_at']
                    WHEN 'pages' THEN ARRAY['first_at','delivered','omitted','consumed']
                    ELSE ARRAY['delivery_at','delivery_until','exposure_until'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
          IF relation.nspname='public' THEN
            allowed := privilege='SELECT' AND relation.relname='goose_db_version';
            IF party='c' THEN
              allowed := allowed OR (relation.relname='channels' AND privilege='SELECT')
                OR (relation.relname IN ('community_identities','identity_account_state') AND privilege IN ('SELECT','INSERT','UPDATE'))
                OR (relation.relname='identity_change_receipts' AND privilege IN ('SELECT','INSERT'));
              allowed := allowed OR (relation.relname='identity_avatar_assets' AND privilege IN ('SELECT','INSERT'));
              IF relation.relname='identity_avatar_assets' AND privilege='UPDATE' THEN
                allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                  AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attname NOT IN ('identity_id','payload') AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
              END IF;
            END IF;
          END IF;
          IF relation.nspname=own_schema AND relation.relname='authorization_gate' AND privilege IN ('INSERT','DELETE') THEN allowed := false; END IF;
          IF relation.nspname=own_schema AND relation.relname='authorization_gate_audit' AND privilege IN ('UPDATE','DELETE') THEN allowed := false; END IF;
          -- 文字业务仍只归 C runtime；独立恢复与普通 business 不能读任务或正文。
          -- 0014 requires image reads and four lifecycle-erasure columns even
          -- with the image API off. Upload insertion/verification stay separate.
          IF party='c' AND relation.nspname='c_posts' THEN
            allowed := (privilege='SELECT' AND relation.relname IN ('schema_meta','protocol_keys','account_publication_control',
              'publication_stop_events','identity_public_labels','posts','post_identity_bindings',
              'publication_tasks','publication_attempts','attempt_contents','command_receipts','payload_cleanup','images'))
              OR (privilege='INSERT' AND relation.relname IN ('protocol_keys','account_publication_control','publication_stop_events',
              'identity_public_labels','posts','post_identity_bindings','publication_tasks','publication_attempts',
              'attempt_contents','command_receipts','payload_cleanup'))
              OR (privilege='UPDATE' AND relation.relname IN ('account_publication_control','posts','publication_tasks',
              'publication_attempts','attempt_contents','command_receipts','payload_cleanup'));
            allowed := allowed OR (relation.relname IN ('post_view_totals','post_daily_views','feed_preferences') AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='post_edit_receipts' AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='post_edit_media' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='thumbnails' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='thumbnail_storage' AND privilege='SELECT')
              OR (relation.relname='thumbnail_cache_outbox' AND privilege IN ('SELECT','UPDATE','DELETE'))
              OR (relation.relname='post_tag_terms' AND privilege IN ('SELECT','INSERT','DELETE'))
              -- 0039 author blocks: runtime reads, creates and removes its own
              -- rows; the public snapshot stays immutable (no UPDATE).
              OR (relation.relname='blocked_authors' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='search_content_revision' AND privilege IN ('SELECT','UPDATE'))
              OR (relation.relname IN ('read_identity_versions','read_account_versions','read_feed_scope_versions','read_feed_post_versions') AND privilege='SELECT')
              OR (relation.relname IN ('post_search_documents','post_search_document_state') AND privilege='SELECT')
              OR (relation.relname IN ('post_search_vector_settings','post_search_embedding_state','post_search_embeddings') AND privilege='SELECT')
              OR (relation.relname='post_search_vector_tasks' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='post_search_debug_audit' AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname IN ('post_search_pinyin_chars','post_search_alias_documents','post_search_alias_document_state') AND privilege='SELECT')
              OR (relation.relname='post_search_dictionary_entries' AND privilege IN ('SELECT','INSERT','UPDATE'))
              OR (relation.relname='post_search_dictionary_versions' AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='post_search_feedback_events' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname IN ('post_search_comment_documents','post_search_comment_document_state') AND privilege='SELECT')
              OR (relation.relname IN ('post_search_ocr_documents','post_search_ocr_backfill_state') AND privilege='SELECT')
              OR (relation.relname='post_search_ocr_tasks' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname IN ('post_search_index_versions','post_search_versioned_embeddings','post_search_versioned_embedding_state','post_search_versioned_backfill_state','post_search_index_evaluations') AND privilege='SELECT')
              OR (relation.relname='post_search_versioned_vector_tasks' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname IN ('post_search_query_trends','post_search_query_candidates') AND privilege IN ('SELECT','INSERT','UPDATE','DELETE'))
              OR (relation.relname='ranking_snapshots' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='ranking_posts' AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='ranking_channel_data' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname IN ('hot_snapshots','hot_shard_data') AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname IN ('hot_snapshot_shards','hot_blocks') AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='hot_rank_snapshots' AND privilege IN ('SELECT','INSERT','DELETE'))
              OR (relation.relname='hot_rank_items' AND privilege IN ('SELECT','INSERT'))
              OR (relation.relname='ranking_inputs' AND privilege='SELECT')
              OR (relation.relname IN ('post_daily_views','feed_preferences') AND privilege='DELETE')
              OR (relation.relname IN ('post_likes','post_favorites','post_interaction_versions','post_reposts','post_repost_versions','post_search_history','hidden_posts') AND privilege IN ('SELECT','INSERT','DELETE'));
            -- 0026 private repost archives retain only their account/post
            -- fence's version update; archive rows remain immutable.
            IF relation.relname='hidden_posts' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attname NOT IN ('hidden','version') AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname IN ('post_interaction_versions','post_repost_versions') AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attname<>'version' AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='post_search_vector_tasks' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname NOT IN ('state','attempts','available_at','lease_owner','lease_expires_at','last_error','updated_at')
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='post_search_ocr_tasks' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname NOT IN ('state','attempts','available_at','lease_owner','lease_expires_at','last_error','updated_at')
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='post_search_versioned_vector_tasks' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname NOT IN ('state','attempts','available_at','lease_owner','lease_expires_at','last_error','updated_at')
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname IN ('post_view_totals','feed_preferences') AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid
                  AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname WHEN 'post_view_totals' THEN ARRAY['view_count'] ELSE ARRAY['blocked_channel_ids','revision'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='post_search_history' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attname NOT IN ('keyword','sort_at') AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='ranking_snapshots' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname<>'channel_ids' AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='ranking_inputs' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname<>'revision' AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='images' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a
                  WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                    AND a.attname NOT IN ('payload','erased_at','grant_digest','grant_expires_at')
                    AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF relation.relname='post_edit_media' AND privilege='UPDATE' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND a.attname<>'command_digest' AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
          IF party='c' AND relation.nspname='c_comments' THEN
            allowed := (privilege IN ('SELECT','INSERT') AND relation.relname IN ('protocol_keys','tasks','attempts','receipts','snapshots','images','likes'))
              OR (privilege='SELECT' AND relation.relname IN ('read_scope_versions','read_post_versions','read_comment_versions'))
              OR (privilege='DELETE' AND relation.relname IN ('snapshots','likes'));
            IF privilege='UPDATE' AND relation.relname IN ('tasks','attempts','images') THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid
                  AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname WHEN 'tasks' THEN ARRAY['owner_visible','abandoned_at','deleted_at','moderation_hidden'] WHEN 'images' THEN ARRAY['payload','metadata','erased_at'] ELSE ARRAY['state','terminal_at','failure_code','body'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
          -- 0028 inbox event facts are written only by owner triggers. Runtime
          -- may read its recipient facts and acknowledge exactly two columns.
          IF party='c' AND relation.nspname='c_inbox' THEN
            allowed := privilege='SELECT' AND relation.relname IN ('records','like_events');
            IF privilege='UPDATE' AND relation.relname='records' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid
                  AND a.attnum>0 AND NOT a.attisdropped AND a.attname NOT IN ('read_version','seen_like_count')
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
          -- Common C lifecycle grants from 0015/0018, without optional
          -- moderator access, decisions, report/evidence insertion or appeals.
          IF party='c' AND relation.nspname='c_moderation' THEN
            allowed := (privilege='SELECT' AND relation.relname IN ('cases','reports','notifications','legacy_restrictions','access_sessions','roles','sanctions'))
              OR (privilege='INSERT' AND relation.relname='notifications')
              OR (privilege='DELETE' AND relation.relname IN ('notifications','access_sessions','roles'));
            IF privilege='UPDATE' AND relation.relname='notifications' THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid
                  AND a.attnum>0 AND NOT a.attisdropped AND a.attname<>'read_at'
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
            IF privilege='SELECT' AND relation.relname IN ('access_sessions','roles','sanctions') THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'SELECT')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname WHEN 'sanctions' THEN ARRAY['account_id','action','revoked_at','ends_at'] ELSE ARRAY['account_id'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'SELECT'));
            END IF;
            IF (privilege='UPDATE' AND relation.relname IN ('cases','reports','legacy_restrictions')) OR (privilege='INSERT' AND relation.relname='legacy_restrictions') THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,privilege)
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname WHEN 'cases' THEN ARRAY['state','outcome','explanation','version'] WHEN 'reports' THEN ARRAY['reporter_account_id','identity_id'] ELSE ARRAY['account_id','ban_state','ban_ends_at','mute_state','mute_ends_at'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,privilege));
            END IF;
          END IF;
          -- 0024 lifecycle cleanup applies even with the DM API disabled.
          -- Sending, operation receipts and immutable evidence remain outside
          -- this baseline; do not admit the optional full DM grant here.
          IF party='c' AND relation.nspname='c_dm' THEN
            allowed := (privilege='SELECT' AND relation.relname IN ('conversations','messages','media','settings','blocks'))
              OR (privilege='DELETE' AND relation.relname='blocks');
            IF privilege='UPDATE' AND relation.relname IN ('conversations','messages','media','settings') THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid
                  AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname
                    WHEN 'conversations' THEN ARRAY['revision']
                    WHEN 'messages' THEN ARRAY['body','acknowledged','read']
                    WHEN 'media' THEN ARRAY['bytes']
                    ELSE ARRAY['version','note','pinned','muted','hidden_through','deleted_through'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
          -- Shared quota metadata is service-local and contains no credentials,
          -- email, community identity or body. Policy and singleton authority
          -- remain owner-only; runtime can only persist loss/dirty recovery.
          IF relation.nspname=party||'_rate_limit' THEN
            allowed := (relation.relname='namespace' AND privilege='SELECT')
              OR (party='c' AND relation.relname='admissions' AND privilege IN ('SELECT','INSERT','DELETE'));
            IF privilege='UPDATE' AND (relation.relname='namespace' OR (party='c' AND relation.relname='admissions')) THEN
              allowed := NOT has_table_privilege(audit_role,relation.oid,'UPDATE')
                AND NOT EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=relation.oid AND a.attnum>0 AND NOT a.attisdropped
                  AND NOT (a.attname=ANY(CASE relation.relname WHEN 'namespace' THEN ARRAY['generation','run_id','state','barrier_until','dirty_until'] ELSE ARRAY['state','generation','incarnation','confirmed_at','deadline'] END))
                  AND has_column_privilege(audit_role,relation.oid,a.attname,'UPDATE'));
            END IF;
          END IF;
        END IF;
        IF granted AND NOT allowed THEN RAISE EXCEPTION 'operational role acquired noncontract table privilege'; END IF;
      END LOOP;
    END LOOP;
    FOR relation IN
      SELECT c.oid,n.nspname,c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
      WHERE n.nspname NOT LIKE 'pg_%' AND c.relkind='S'
    LOOP
      FOREACH privilege IN ARRAY ARRAY['USAGE','SELECT','UPDATE'] LOOP
        allowed := privilege='USAGE' AND relation.nspname=own_schema AND
          (audit_role=runtime_role OR (audit_role=recovery_role AND relation.relname='authorization_gate_audit_event_id_seq'));
        allowed := allowed OR (party='c' AND audit_role=runtime_role AND privilege='USAGE'
          AND relation.nspname='c_posts' AND relation.relname IN ('publication_ordinal_seq','acceptance_ordinal_seq','post_reposts_ordinal_seq'));
        allowed := allowed OR (party='c' AND audit_role=runtime_role AND privilege IN ('USAGE','SELECT')
          AND relation.nspname='c_posts' AND relation.relname IN ('post_search_index_revision_seq','post_search_debug_audit_id_seq','post_search_dictionary_version_seq','post_search_feedback_events_id_seq'));
        IF has_sequence_privilege(audit_role,relation.oid,privilege) AND NOT allowed THEN RAISE EXCEPTION 'operational role acquired noncontract sequence privilege'; END IF;
      END LOOP;
    END LOOP;
  END LOOP;
  IF party='v' AND (has_column_privilege(runtime_role,'v_auth.authorization_gate','authorization_generation','UPDATE')
    OR has_column_privilege(runtime_role,'v_auth.authorization_gate','opened_at','UPDATE')) THEN
    RAISE EXCEPTION 'V runtime acquired Gate recovery columns';
  END IF;
END $$;
