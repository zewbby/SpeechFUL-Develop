-- Run as the controlled migration owner after Goose, never as the API.
REVOKE ALL ON SCHEMA public FROM PUBLIC;
REVOKE ALL ON SCHEMA c_auth FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA c_auth FROM PUBLIC;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA c_auth FROM PUBLIC;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA c_auth FROM PUBLIC;
REVOKE ALL ON public.sessions FROM hnuhole_c_runtime;
REVOKE ALL ON ALL TABLES IN SCHEMA c_auth FROM hnuhole_c_runtime;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA c_auth FROM hnuhole_c_runtime;
REVOKE ALL ON SCHEMA c_auth FROM hnuhole_c_runtime;
REVOKE ALL ON public.channels FROM hnuhole_c_runtime;
REVOKE ALL ON public.identity_account_state,public.community_identities,public.identity_change_receipts FROM hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON public.identity_avatar_assets FROM hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
-- A --no-privileges restore regains default PUBLIC function EXECUTE.
-- Earlier-version startup fixtures also use this file before 0025 exists.
DO $$ BEGIN
 IF to_regprocedure('public.guard_identity_avatar()') IS NOT NULL THEN
  REVOKE ALL ON FUNCTION public.guard_identity_avatar() FROM PUBLIC;
 END IF;
 IF to_regprocedure('public.bind_identity_avatar()') IS NOT NULL THEN
  REVOKE ALL ON FUNCTION public.bind_identity_avatar() FROM PUBLIC;
 END IF;
 IF to_regprocedure('public.close_identity_avatars()') IS NOT NULL THEN
  REVOKE ALL ON FUNCTION public.close_identity_avatars() FROM PUBLIC;
 END IF;
END $$;
REVOKE ALL ON ALL TABLES IN SCHEMA c_auth FROM hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA c_auth FROM hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON SCHEMA c_auth FROM hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON public.sessions FROM hnuhole_business;
GRANT USAGE ON SCHEMA c_auth,public TO hnuhole_c_runtime;
GRANT SELECT ON ALL TABLES IN SCHEMA c_auth TO hnuhole_c_runtime;
-- Password-login failure state is separate from account/session authority.
DO $$ BEGIN
 IF to_regclass('c_auth.password_login_limits') IS NOT NULL THEN
  GRANT SELECT,INSERT,UPDATE ON c_auth.password_login_limits TO hnuhole_c_runtime;
 END IF;
END $$;
GRANT INSERT ON c_auth.account_restrictions,c_auth.accounts,c_auth.auth_challenges,c_auth.authorization_gate_audit,c_auth.closure_requests,c_auth.credential_change_intents,c_auth.passkeys,c_auth.receipt_outbox,c_auth.recent_device_replacement,c_auth.recovery_codes,c_auth.request_results,c_auth.reset_intents,c_auth.sessions,c_auth.signup_intents,c_auth.slot_ledger TO hnuhole_c_runtime;
GRANT UPDATE ON c_auth.account_restrictions,c_auth.accounts,c_auth.auth_challenges,c_auth.authorization_gate,c_auth.closure_requests,c_auth.credential_change_intents,c_auth.passkeys,c_auth.receipt_outbox,c_auth.recent_device_replacement,c_auth.recovery_codes,c_auth.request_results,c_auth.reset_intents,c_auth.sessions,c_auth.signup_intents,c_auth.slot_ledger TO hnuhole_c_runtime;
GRANT DELETE ON c_auth.auth_challenges,c_auth.closure_requests,c_auth.credential_change_intents,c_auth.passkeys,c_auth.receipt_outbox,c_auth.recent_device_replacement,c_auth.recovery_codes,c_auth.reset_intents,c_auth.security_events,c_auth.sessions TO hnuhole_c_runtime;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA c_auth TO hnuhole_c_runtime;
GRANT SELECT ON public.channels TO hnuhole_c_runtime;
GRANT SELECT,INSERT,UPDATE ON public.identity_account_state,public.community_identities TO hnuhole_c_runtime;
GRANT SELECT,INSERT ON public.identity_change_receipts TO hnuhole_c_runtime;
GRANT SELECT,INSERT ON public.identity_avatar_assets TO hnuhole_c_runtime;
GRANT UPDATE(identity_id,payload) ON public.identity_avatar_assets TO hnuhole_c_runtime;
GRANT USAGE ON SCHEMA c_auth TO hnuhole_c_recovery;
GRANT SELECT,UPDATE ON c_auth.authorization_gate TO hnuhole_c_recovery;
GRANT SELECT,INSERT ON c_auth.authorization_gate_audit TO hnuhole_c_recovery;
GRANT USAGE ON SEQUENCE c_auth.authorization_gate_audit_event_id_seq TO hnuhole_c_recovery;
GRANT USAGE ON SCHEMA public TO hnuhole_business;
GRANT SELECT ON public.channels TO hnuhole_business;

GRANT USAGE ON SCHEMA public TO hnuhole_c_runtime;
GRANT SELECT ON public.goose_db_version TO hnuhole_c_runtime;

REVOKE INSERT ON c_auth.authorization_gate FROM hnuhole_c_runtime;

-- PostgreSQL row-locking requires UPDATE on at least one column; event content is never edited.
GRANT UPDATE(event_id) ON c_auth.security_events TO hnuhole_c_runtime;
GRANT INSERT ON c_auth.security_events TO hnuhole_c_runtime;

-- 文字发布与认证共享最终事务，但 C runtime 只有逐表／逐列 DML。
-- business 与 recovery 角色不能取得正文、任务、命令回执或 stop event。
REVOKE ALL ON SCHEMA c_posts FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON ALL TABLES IN SCHEMA c_posts FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA c_posts FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA c_posts FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
GRANT USAGE ON SCHEMA c_posts TO hnuhole_c_runtime;
DO $$ BEGIN IF to_regclass('c_posts.search_content_revision') IS NOT NULL THEN
 GRANT SELECT,UPDATE ON c_posts.search_content_revision TO hnuhole_c_runtime;
 GRANT EXECUTE ON FUNCTION c_posts.advance_search_content_revision() TO hnuhole_c_runtime;
 END IF; END $$;
GRANT SELECT ON c_posts.schema_meta,c_posts.protocol_keys,c_posts.account_publication_control,c_posts.publication_stop_events,
    c_posts.identity_public_labels,c_posts.posts,c_posts.post_identity_bindings,c_posts.publication_tasks,
    c_posts.publication_attempts,c_posts.attempt_contents,c_posts.command_receipts,c_posts.payload_cleanup
    TO hnuhole_c_runtime;
GRANT INSERT ON c_posts.protocol_keys,c_posts.account_publication_control,c_posts.publication_stop_events,c_posts.identity_public_labels,
    c_posts.posts,c_posts.post_identity_bindings,c_posts.publication_tasks,c_posts.publication_attempts,
    c_posts.attempt_contents,c_posts.command_receipts,c_posts.payload_cleanup TO hnuhole_c_runtime;
GRANT UPDATE(stop_generation,last_public_identity_id,last_public_at,last_public_ordinal)
    ON c_posts.account_publication_control TO hnuhole_c_runtime;
GRANT UPDATE(visibility,published_attempt_version,published_at,publication_ordinal,deleted_at)
    ON c_posts.posts TO hnuhole_c_runtime;
GRANT UPDATE(latest_attempt_version,owner_visible) ON c_posts.publication_tasks TO hnuhole_c_runtime;
GRANT UPDATE(state,terminal_at,failure_code) ON c_posts.publication_attempts TO hnuhole_c_runtime;
-- guard_content 仅接受一次整份擦除；授予这些列也不能改写已授权文字。
GRANT UPDATE(title,body,erased_at) ON c_posts.attempt_contents TO hnuhole_c_runtime;
DO $$ BEGIN IF to_regclass('c_posts.post_tag_terms') IS NOT NULL THEN
 GRANT SELECT,INSERT,DELETE ON c_posts.post_tag_terms TO hnuhole_c_runtime;
 GRANT UPDATE(tags) ON c_posts.posts,c_posts.attempt_contents TO hnuhole_c_runtime;
 GRANT EXECUTE ON FUNCTION c_posts.tag_keys(text[]),c_posts.valid_tags(text[]) TO hnuhole_c_runtime;
 END IF; END $$;
-- 仅账号正式关闭后的墓碑收缩可通过 guard_receipt；原始结果不可改写。
GRANT UPDATE(owner_account_id,outcome,task_id,post_id,attempt_version,task_state,error_code)
    ON c_posts.command_receipts TO hnuhole_c_runtime;
GRANT UPDATE(state) ON c_posts.payload_cleanup TO hnuhole_c_runtime;
GRANT USAGE ON SEQUENCE c_posts.publication_ordinal_seq,c_posts.acceptance_ordinal_seq TO hnuhole_c_runtime;
GRANT EXECUTE ON FUNCTION c_posts.allocate_identity_label(uuid) TO hnuhole_c_runtime;
DO $$ BEGIN
 IF to_regclass('c_posts.post_edit_receipts') IS NOT NULL THEN
  GRANT SELECT,INSERT ON c_posts.post_edit_receipts TO hnuhole_c_runtime;
  GRANT UPDATE(edit_revision,edited_at,edited_title,edited_body,edited_image_ids) ON c_posts.posts TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.post_edit_media TO hnuhole_c_runtime;
  GRANT UPDATE(command_digest) ON c_posts.post_edit_media TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0020: account-private interactions, including closure with HTTP disabled.
DO $$ BEGIN
 IF to_regclass('c_posts.post_likes') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.post_likes,c_posts.post_favorites TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0019: closure cleanup also runs when post HTTP endpoints are disabled.
DO $$ BEGIN
 IF to_regclass('c_posts.feed_preferences') IS NOT NULL THEN
  GRANT SELECT,INSERT ON c_posts.post_view_totals,c_posts.post_daily_views,c_posts.feed_preferences TO hnuhole_c_runtime;
  GRANT UPDATE(view_count) ON c_posts.post_view_totals TO hnuhole_c_runtime;
  GRANT UPDATE(blocked_channel_ids,revision) ON c_posts.feed_preferences TO hnuhole_c_runtime;
  GRANT DELETE ON c_posts.post_daily_views,c_posts.feed_preferences TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0029: private history and account closure remain independent of post HTTP.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_history') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.post_search_history TO hnuhole_c_runtime;
  GRANT UPDATE(keyword,sort_at) ON c_posts.post_search_history TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0031 stores only derived rank order. Cascading retention is owned by the
-- snapshot FK; runtime cannot update published rows or delete individual ranks.
DO $$ BEGIN
 IF to_regclass('c_posts.ranking_snapshots') IS NOT NULL THEN
  GRANT SELECT ON c_posts.ranking_inputs TO hnuhole_c_runtime;
  GRANT UPDATE(revision) ON c_posts.ranking_inputs TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.ranking_snapshots TO hnuhole_c_runtime;
  GRANT UPDATE(channel_ids) ON c_posts.ranking_snapshots TO hnuhole_c_runtime;
  GRANT SELECT,INSERT ON c_posts.ranking_posts TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.ranking_channel_data TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0034 global hotlist keeps candidate blocks immutable. Retention cascades
-- from snapshots and unreferenced shard metadata, never individual candidates.
DO $$ BEGIN
 IF to_regclass('c_posts.hot_snapshots') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.hot_snapshots,c_posts.hot_shard_data TO hnuhole_c_runtime;
  GRANT SELECT,INSERT ON c_posts.hot_snapshot_shards,c_posts.hot_blocks TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0068 hot rank v2 immutable snapshots and ranked candidates. Retention
-- cascades from the snapshot FK; candidates themselves are append-only.
DO $$ BEGIN
 IF to_regclass('c_posts.hot_rank_snapshots') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.hot_rank_snapshots TO hnuhole_c_runtime;
  GRANT SELECT,INSERT ON c_posts.hot_rank_items TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0014's image triggers also protect text-only writes. Lifecycle cleanup
-- must erase existing bytes/grants even when the image HTTP API is disabled.
-- Upload insertion and verification columns remain a separate opt-in grant.
DO $$ BEGIN
 IF to_regclass('c_posts.images') IS NOT NULL THEN
  GRANT SELECT ON c_posts.images TO hnuhole_c_runtime;
  GRANT UPDATE(payload,erased_at,grant_digest,grant_expires_at)
   ON c_posts.images TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0016 lifecycle hooks run even with the comment HTTP feature disabled.
DO $$ BEGIN
 IF to_regnamespace('c_comments') IS NOT NULL THEN
  GRANT USAGE ON SCHEMA c_comments TO hnuhole_c_runtime;
  GRANT SELECT ON c_comments.tasks,c_comments.attempts TO hnuhole_c_runtime;
  GRANT UPDATE(owner_visible) ON c_comments.tasks TO hnuhole_c_runtime;
  GRANT UPDATE(state,terminal_at,failure_code,body) ON c_comments.attempts TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0015 lifecycle hooks execute on old post/closure paths even when moderation
-- HTTP features are disabled. Grant only their cleanup operations here.
DO $$ BEGIN
 IF to_regnamespace('c_moderation') IS NOT NULL THEN
  GRANT USAGE ON SCHEMA c_moderation TO hnuhole_c_runtime;
  GRANT SELECT ON c_moderation.cases,c_moderation.reports,c_moderation.notifications TO hnuhole_c_runtime;
  GRANT UPDATE(state,outcome,explanation,version) ON c_moderation.cases TO hnuhole_c_runtime;
  GRANT UPDATE(reporter_account_id,identity_id) ON c_moderation.reports TO hnuhole_c_runtime;
  GRANT INSERT,DELETE ON c_moderation.notifications TO hnuhole_c_runtime;
  GRANT SELECT(account_id),DELETE ON c_moderation.access_sessions,c_moderation.roles TO hnuhole_c_runtime;
  -- Old trusted ban/mute commands keep a separate baseline when 0015 exists.
  GRANT SELECT ON c_moderation.legacy_restrictions TO hnuhole_c_runtime;
  GRANT SELECT(account_id,action,revoked_at,ends_at) ON c_moderation.sanctions TO hnuhole_c_runtime;
  GRANT INSERT(account_id,ban_state,ban_ends_at,mute_state,mute_ends_at),
   UPDATE(ban_state,ban_ends_at,mute_state,mute_ends_at)
   ON c_moderation.legacy_restrictions TO hnuhole_c_runtime;
  GRANT UPDATE(moderation_rename_required) ON public.community_identities TO hnuhole_c_runtime;
 END IF;
END $$;

-- Comment lifecycle cleanup remains active when comment HTTP is disabled.
DO $$ BEGIN
 IF to_regclass('c_posts.post_interaction_versions') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.post_interaction_versions TO hnuhole_c_runtime;
  GRANT UPDATE(version) ON c_posts.post_interaction_versions TO hnuhole_c_runtime;
 END IF;
END $$;

-- Comment lifecycle cleanup remains active when comment HTTP is disabled.
DO $$ BEGIN
 IF to_regclass('c_comments.images') IS NOT NULL THEN
  GRANT SELECT ON c_comments.images TO hnuhole_c_runtime;
  GRANT UPDATE(payload,metadata,erased_at) ON c_comments.images TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0026 private repost writes and account/identity lifecycle cleanup.
DO $$ BEGIN
 IF to_regclass('c_posts.post_reposts') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.post_reposts,c_posts.post_repost_versions TO hnuhole_c_runtime;
  GRANT UPDATE(version) ON c_posts.post_repost_versions TO hnuhole_c_runtime;
  GRANT USAGE ON SEQUENCE c_posts.post_reposts_ordinal_seq TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0024 cleanup must remain possible with DM HTTP disabled. No send/report insert.
DO $$ BEGIN
 IF to_regclass('c_dm.blocks') IS NOT NULL THEN
  GRANT USAGE ON SCHEMA c_dm TO hnuhole_c_runtime;
  GRANT SELECT ON c_dm.conversations,c_dm.messages,c_dm.media,c_dm.settings,c_dm.blocks TO hnuhole_c_runtime;
  GRANT UPDATE(revision) ON c_dm.conversations TO hnuhole_c_runtime;
  GRANT UPDATE(body,acknowledged,read) ON c_dm.messages TO hnuhole_c_runtime;
  GRANT UPDATE(bytes) ON c_dm.media TO hnuhole_c_runtime;
  GRANT UPDATE(version,note,pinned,muted,hidden_through,deleted_through) ON c_dm.settings TO hnuhole_c_runtime;
  GRANT DELETE ON c_dm.blocks TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0027: transient admission facts only. Runtime cannot create/reinitialize the
-- durable namespace, alter its singleton identity, or grant cross-domain access.
DO $$ BEGIN
 IF to_regclass('c_rate_limit.admissions') IS NOT NULL THEN
  REVOKE ALL ON SCHEMA c_rate_limit FROM PUBLIC;
  REVOKE ALL ON ALL TABLES IN SCHEMA c_rate_limit FROM PUBLIC,hnuhole_c_runtime;
  GRANT USAGE ON SCHEMA c_rate_limit TO hnuhole_c_runtime;
  GRANT SELECT ON c_rate_limit.namespace TO hnuhole_c_runtime;
  GRANT UPDATE(generation,run_id,state,barrier_until,dirty_until) ON c_rate_limit.namespace TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_rate_limit.admissions TO hnuhole_c_runtime;
  GRANT UPDATE(state,generation,incarnation,confirmed_at,deadline) ON c_rate_limit.admissions TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0028 recipient inbox: restores with --no-privileges must also remove default
-- PUBLIC EXECUTE from trigger-only SECURITY DEFINER functions.
DO $$ BEGIN
 IF to_regclass('c_inbox.records') IS NOT NULL THEN
  REVOKE ALL ON SCHEMA c_inbox FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON ALL TABLES IN SCHEMA c_inbox FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON ALL FUNCTIONS IN SCHEMA c_inbox FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT USAGE ON SCHEMA c_inbox TO hnuhole_c_runtime;
  GRANT SELECT ON c_inbox.records,c_inbox.like_events TO hnuhole_c_runtime;
  GRANT UPDATE(read_version,seen_like_count) ON c_inbox.records TO hnuhole_c_runtime;
  GRANT UPDATE(read_at) ON c_moderation.notifications TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0036 account-private hidden posts and closure cleanup.
DO $$ BEGIN
 IF to_regclass('c_posts.hidden_posts') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.hidden_posts TO hnuhole_c_runtime;
  GRANT UPDATE(hidden,version) ON c_posts.hidden_posts TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0039 account-level author blocks and the symmetric visibility predicate.
DO $$ BEGIN
 IF to_regclass('c_posts.blocked_authors') IS NOT NULL THEN
  GRANT SELECT,INSERT,DELETE ON c_posts.blocked_authors TO hnuhole_c_runtime;
  GRANT EXECUTE ON FUNCTION c_posts.accounts_blocked(uuid,uuid) TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0041: only source-table triggers can advance private prepared-read facts.
DO $$ BEGIN
 IF to_regclass('c_comments.read_scope_versions') IS NOT NULL THEN
  REVOKE ALL ON c_comments.read_scope_versions,c_comments.read_post_versions,c_comments.read_comment_versions,
   c_posts.read_identity_versions,c_posts.read_account_versions FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_comments.read_scope_versions,c_comments.read_post_versions,c_comments.read_comment_versions,
   c_posts.read_identity_versions,c_posts.read_account_versions TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_comments.advance_read_versions() FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
 END IF;
END $$;

-- 0042: feed/media proofs are private read-only runtime facts as well.
DO $$ BEGIN
 IF to_regclass('c_posts.read_feed_scope_versions') IS NOT NULL THEN
  REVOKE ALL ON c_posts.read_feed_scope_versions,c_posts.read_feed_post_versions
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.read_feed_scope_versions,c_posts.read_feed_post_versions TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.advance_feed_read_versions()
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
 END IF;
END $$;

-- 0047: read-model maintenance and readiness are owner/trigger operations.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_documents') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_documents,c_posts.post_search_document_state
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_documents,c_posts.post_search_document_state TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.refresh_post_search_document(uuid),c_posts.sync_post_search_document(),
   c_posts.backfill_post_search_documents(integer),c_posts.validate_post_search_documents(),c_posts.current_post_search_documents(uuid)
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
 END IF;
END $$;

-- 0056+: recommendation state and its invoker accounting triggers.
DO $$ BEGIN
 IF to_regnamespace('c_recommendation') IS NOT NULL THEN
  REVOKE ALL ON SCHEMA c_recommendation FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON ALL TABLES IN SCHEMA c_recommendation FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON ALL FUNCTIONS IN SCHEMA c_recommendation FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT USAGE ON SCHEMA c_recommendation TO hnuhole_c_runtime;
  GRANT SELECT ON ALL TABLES IN SCHEMA c_recommendation TO hnuhole_c_runtime;
  GRANT INSERT,DELETE ON c_recommendation.accounts,c_recommendation.rounds,c_recommendation.pages,c_recommendation.intents,c_recommendation.history TO hnuhole_c_runtime;
  GRANT UPDATE(live_rows,live_bytes,live_units,reserved_rows,reserved_bytes,reserved_units,write_debt_bytes,reserved_writes) ON c_recommendation.control TO hnuhole_c_runtime;
  GRANT UPDATE(epoch,disabled,revision,last_at) ON c_recommendation.accounts TO hnuhole_c_runtime;
  GRANT UPDATE(future_rows,future_exposures,future_writes,revision,last_at) ON c_recommendation.rounds TO hnuhole_c_runtime;
  GRANT UPDATE(first_at,delivered,omitted,consumed) ON c_recommendation.pages TO hnuhole_c_runtime;
  GRANT UPDATE(delivery_at,delivery_until,exposure_until) ON c_recommendation.history TO hnuhole_c_runtime;
  GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA c_recommendation TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0060: phase-one hybrid search vector state and tasks. Runtime can read
-- vectors/state/settings, claim/update tasks, insert backfill tasks and audit
-- debug access; vector write-back and configuration are security-definer RPCs.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_vector_settings') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_vector_settings,c_posts.post_search_embedding_state,
   c_posts.post_search_embeddings,c_posts.post_search_vector_tasks,c_posts.post_search_debug_audit
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON SEQUENCE c_posts.post_search_index_revision_seq,c_posts.post_search_debug_audit_id_seq
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_vector_settings,c_posts.post_search_embedding_state,c_posts.post_search_embeddings TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.post_search_vector_tasks TO hnuhole_c_runtime;
  GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
   ON c_posts.post_search_vector_tasks TO hnuhole_c_runtime;
  GRANT INSERT,SELECT ON c_posts.post_search_debug_audit TO hnuhole_c_runtime;
  GRANT USAGE,SELECT ON SEQUENCE c_posts.post_search_debug_audit_id_seq,c_posts.post_search_index_revision_seq TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.post_search_vector_text(text,text,text[],text,integer),
   c_posts.post_search_content_hash(text,text,text[],text,integer),
   c_posts.refresh_post_search_embedding_state(uuid),c_posts.sync_post_search_embedding_state(),
   c_posts.configure_post_search_vectors(text,text,integer,integer),
   c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea)
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT EXECUTE ON FUNCTION c_posts.configure_post_search_vectors(text,text,integer,integer),
   c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea) TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0061: phase-two search dictionary, alias/pinyin projection, feedback events.
-- Runtime reads the maintained dictionary/alias index, writes dictionary
-- upserts/version rows, inserts anonymized feedback events and runs the
-- owner-defined backfill/reset RPCs; other trigger functions remain owner-only.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_dictionary_entries') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_pinyin_chars,c_posts.post_search_dictionary_entries,
   c_posts.post_search_dictionary_versions,c_posts.post_search_alias_documents,
   c_posts.post_search_alias_document_state,c_posts.post_search_feedback_events
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON SEQUENCE c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_pinyin_chars,c_posts.post_search_alias_documents,
   c_posts.post_search_alias_document_state TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,UPDATE ON c_posts.post_search_dictionary_entries TO hnuhole_c_runtime;
  GRANT SELECT,INSERT ON c_posts.post_search_dictionary_versions TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.post_search_feedback_events TO hnuhole_c_runtime;
  GRANT USAGE,SELECT ON SEQUENCE c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.post_search_pinyin(text,boolean),
   c_posts.refresh_post_search_alias_document(uuid),c_posts.sync_post_search_alias_document(),
   c_posts.backfill_post_search_alias_documents(integer),c_posts.reset_post_search_alias_document_state()
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT EXECUTE ON FUNCTION c_posts.backfill_post_search_alias_documents(integer),
   c_posts.reset_post_search_alias_document_state() TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0063: phase-three feedback operations aggregate trends and reviewable query
-- candidates. Only normalized aggregate state is stored; runtime has bounded DML.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_query_candidates') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_query_trends,c_posts.post_search_query_candidates
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT,INSERT,UPDATE,DELETE ON c_posts.post_search_query_trends TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,UPDATE,DELETE ON c_posts.post_search_query_candidates TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0064: phase-three comment search projection. Runtime reads the synchronized
-- projection and runs owner-defined backfill/reset RPCs; triggers stay owner-only.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_comment_documents') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_comment_documents,c_posts.post_search_comment_document_state
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_comment_documents,c_posts.post_search_comment_document_state TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.current_post_search_comment_documents(uuid),
   c_posts.refresh_post_search_comment_document(uuid),
   c_posts.refresh_post_search_comment_documents_for_post(uuid),
   c_posts.sync_post_search_comment_document(),
   c_posts.backfill_post_search_comment_documents(integer),
   c_posts.reset_post_search_comment_document_state()
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT EXECUTE ON FUNCTION c_posts.backfill_post_search_comment_documents(integer),
   c_posts.reset_post_search_comment_document_state() TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0065: phase-three image OCR documents/tasks. Runtime reads documents, claims
-- tasks and runs owner-defined commit/correct/requeue/backfill RPCs.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_ocr_documents') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_ocr_documents,c_posts.post_search_ocr_tasks,c_posts.post_search_ocr_backfill_state
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_ocr_documents,c_posts.post_search_ocr_backfill_state TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.post_search_ocr_tasks TO hnuhole_c_runtime;
  GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
   ON c_posts.post_search_ocr_tasks TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.current_post_search_ocr_sources(uuid),
   c_posts.refresh_post_search_ocr_for_post(uuid),c_posts.sync_post_search_ocr_source(),
   c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer),
   c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),
   c_posts.requeue_post_search_ocr(uuid,uuid,text),
   c_posts.backfill_post_search_ocr_tasks(integer)
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT EXECUTE ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer),
   c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),
   c_posts.requeue_post_search_ocr(uuid,uuid,text),
   c_posts.backfill_post_search_ocr_tasks(integer) TO hnuhole_c_runtime;
 END IF;
END $$;

-- 0066: phase-three model/index version registry, shadow/active versioned
-- embeddings and evaluation reports. Runtime reads state/results and executes
-- owner-defined register/backfill/commit/switch/retire/evaluate/import RPCs.
DO $$ BEGIN
 IF to_regclass('c_posts.post_search_index_versions') IS NOT NULL THEN
  REVOKE ALL ON c_posts.post_search_index_versions,c_posts.post_search_versioned_embeddings,
   c_posts.post_search_versioned_embedding_state,c_posts.post_search_versioned_vector_tasks,
   c_posts.post_search_versioned_backfill_state,c_posts.post_search_index_evaluations
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  REVOKE ALL ON SEQUENCE c_posts.post_search_versioned_index_revision_seq,c_posts.post_search_index_evaluations_id_seq
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT SELECT ON c_posts.post_search_index_versions,c_posts.post_search_versioned_embeddings,
   c_posts.post_search_versioned_embedding_state,c_posts.post_search_versioned_backfill_state,
   c_posts.post_search_index_evaluations TO hnuhole_c_runtime;
  GRANT SELECT,INSERT,DELETE ON c_posts.post_search_versioned_vector_tasks TO hnuhole_c_runtime;
  GRANT UPDATE(state,attempts,available_at,lease_owner,lease_expires_at,last_error,updated_at)
   ON c_posts.post_search_versioned_vector_tasks TO hnuhole_c_runtime;
  REVOKE ALL ON FUNCTION c_posts.refresh_post_search_versioned_embedding_for_version(text,uuid),
   c_posts.refresh_post_search_versioned_embedding_state(uuid),
   c_posts.sync_post_search_versioned_embedding_state(),
   c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid),
   c_posts.backfill_post_search_versioned_embeddings(text,integer),
   c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea),
   c_posts.switch_post_search_index_version(text),
   c_posts.retire_post_search_index_version(text),
   c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid),
   c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea)
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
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

-- 0067: phase-three rework; legacy v1 configure syncs registry metadata and
-- OCR commit uses worker lease/attempt token while correction cancels tasks.
DO $$ BEGIN
 IF to_regprocedure('c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer)') IS NOT NULL THEN
  REVOKE ALL ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer)
   FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business;
  GRANT EXECUTE ON FUNCTION c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer) TO hnuhole_c_runtime;
 END IF;
END $$;
