package authprivacyruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacyhttp"
)

// This suite uses the same explicitly disposable, private-socket C database as
// the other SQL suites. Run packages serially; never reset a shared/live schema.
func moderationStartupLab(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	return moderationStartupLabThrough(t, 0)
}

func moderationStartupLabThrough(t *testing.T, ceiling int64) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	ownerDSN, runtimeDSN := os.Getenv("AUTHLAB_C_DSN"), os.Getenv("AUTHLAB_POSTS_RUNTIME_DSN")
	if ownerDSN == "" && runtimeDSN == "" {
		t.Skip("isolated C owner/runtime DSNs absent; startup SQL regression not executed")
	}
	tag := os.Getenv("AUTHLAB_RUNTIME_TAG")
	if ownerDSN == "" || runtimeDSN == "" || os.Getenv("AUTHLAB_ALLOW_SCHEMA_RESET") != "1" || !strings.HasPrefix(tag, "hnuhole_authlab_") {
		t.Fatal("startup test requires an explicitly disposable owner/runtime fixture")
	}
	ctx := context.Background()
	connect := func(dsn, expected string) *pgxpool.Pool {
		config, err := pgxpool.ParseConfig(dsn)
		if err != nil || config.ConnConfig.RuntimeParams["application_name"] != tag {
			t.Fatal("startup fixture marker mismatch")
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal("startup fixture connection failed")
		}
		t.Cleanup(pool.Close)
		var database, user string
		var privileged bool
		var address *string
		err = pool.QueryRow(ctx, `SELECT current_database(),current_user,(SELECT rolsuper OR rolcreatedb OR rolcreaterole FROM pg_roles WHERE rolname=current_user),inet_server_addr()::text`).Scan(&database, &user, &privileged, &address)
		if err != nil || database != "hnuhole_c" || user != expected || privileged || address != nil {
			t.Fatal("refusing reset outside the non-superuser, private-socket C fixture")
		}
		return pool
	}
	owner := connect(ownerDSN, "hnuhole_c")
	runtime := connect(runtimeDSN, "hnuhole_c_runtime")
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `DROP SCHEMA IF EXISTS c_recommendation,c_inbox,c_rate_limit,c_dm,c_comments,c_moderation,c_posts,c_auth CASCADE;
DROP TABLE IF EXISTS public.identity_avatar_assets, public.identity_change_receipts,public.community_identities,public.identity_account_state,public.sessions,public.channels,public.goose_db_version CASCADE;
DROP FUNCTION IF EXISTS public.guard_identity_account_state(),public.guard_community_identity(),public.guard_identity_receipt(),public.check_identity_account_shape() CASCADE`); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../../migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatal("formal C migrations absent")
	}
	// The fixture installs every formal migration below. Its ledger must
	// describe that schema instead of pinning an obsolete startup minimum.
	version, err := strconv.ParseInt(strings.SplitN(filepath.Base(files[len(files)-1]), "_", 2)[0], 10, 64)
	if err != nil {
		t.Fatal("invalid formal migration version", err)
	}
	if ceiling > 0 && ceiling < version {
		version = ceiling
	}
	for _, file := range files {
		fileVersion, err := strconv.ParseInt(strings.SplitN(filepath.Base(file), "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal("invalid formal migration version", err)
		}
		if fileVersion > version {
			break
		}
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(sql), "-- +goose NO TRANSACTION") {
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err = owner.Exec(ctx, strings.SplitN(string(sql), "-- +goose Down", 2)[0]); err != nil {
				t.Fatalf("nontransactional migration %s: %v", filepath.Base(file), err)
			}
			tx, err = owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err = tx.Exec(ctx, strings.SplitN(string(sql), "-- +goose Down", 2)[0]); err != nil {
			t.Fatalf("formal migration %s: %v", filepath.Base(file), err)
		}
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE public.goose_db_version(version_id bigint,is_applied boolean);
REVOKE CREATE,TEMP ON DATABASE hnuhole_c FROM PUBLIC,hnuhole_c_runtime`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO public.goose_db_version VALUES($1,true)`, version); err != nil {
		t.Fatal(err)
	}
	grant, err := os.ReadFile("../../../../infra/postgres/grant-community.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, string(grant)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return owner, runtime
}

func TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres(t *testing.T) {
	owner, runtime := moderationStartupLab(t)
	ctx := context.Background()
	// CheckDatabase is deliberately called without optional Posts/Moderation
	// configuration, exactly as Run does before constructing those features.
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); err != nil {
		t.Fatalf("old C config rejected complete lifecycle cleanup grants: %v", err)
	}
	exec := func(t *testing.T, sql string) {
		t.Helper()
		if _, err := owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, access := range []struct{ name, revoke, grant string }{
		{"access session cleanup", `REVOKE DELETE ON c_moderation.access_sessions FROM hnuhole_c_runtime`, `GRANT DELETE ON c_moderation.access_sessions TO hnuhole_c_runtime`},
		{"case state cleanup", `REVOKE UPDATE(version) ON c_moderation.cases FROM hnuhole_c_runtime`, `GRANT UPDATE(version) ON c_moderation.cases TO hnuhole_c_runtime`},
		{"notification cleanup", `REVOKE DELETE ON c_moderation.notifications FROM hnuhole_c_runtime`, `GRANT DELETE ON c_moderation.notifications TO hnuhole_c_runtime`},
		{"role lookup for cleanup", `REVOKE SELECT(account_id) ON c_moderation.roles FROM hnuhole_c_runtime`, `GRANT SELECT(account_id) ON c_moderation.roles TO hnuhole_c_runtime`},
	} {
		t.Run(access.name, func(t *testing.T) {
			exec(t, access.revoke)
			defer exec(t, access.grant)
			if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabaseSchema) {
				t.Fatalf("common C startup accepted missing cleanup permission: %v", err)
			}
		})
	}
	for _, access := range []struct{ name, revoke, grant string }{
		{"legacy write", `REVOKE UPDATE(mute_state) ON c_moderation.legacy_restrictions FROM hnuhole_c_runtime`, `GRANT UPDATE(mute_state) ON c_moderation.legacy_restrictions TO hnuhole_c_runtime`},
		{"legacy aggregate", `REVOKE SELECT(action) ON c_moderation.sanctions FROM hnuhole_c_runtime`, `GRANT SELECT(action) ON c_moderation.sanctions TO hnuhole_c_runtime`},
	} {
		t.Run(access.name, func(t *testing.T) {
			exec(t, access.revoke)
			defer exec(t, access.grant)
			if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabaseSchema) {
				t.Fatal("common C startup accepted missing legacy grant", err)
			}
		})
	}
	for _, hook := range []struct{ table, name, restore string }{
		{"c_auth.accounts", "moderation_account_closed", `CREATE TRIGGER moderation_account_closed AFTER UPDATE OF state ON c_auth.accounts FOR EACH ROW EXECUTE FUNCTION c_moderation.closed_account()`},
		{"c_posts.posts", "moderation_post_deleted", `CREATE TRIGGER moderation_post_deleted AFTER UPDATE OF visibility ON c_posts.posts FOR EACH ROW EXECUTE FUNCTION c_moderation.deleted_post()`},
	} {
		t.Run(hook.name, func(t *testing.T) {
			exec(t, "DROP TRIGGER "+hook.name+" ON "+hook.table)
			defer exec(t, hook.restore)
			if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabaseSchema) {
				t.Fatalf("common C startup accepted missing lifecycle hook: %v", err)
			}
		})
	}
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); err != nil {
		t.Fatal("restored lifecycle permissions/hooks rejected", err)
	}
	exec(t, `ALTER TABLE c_moderation.legacy_restrictions DROP COLUMN ban_ends_at`)
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabaseSchema) {
		t.Fatal("common C startup accepted missing legacy column", err)
	}
	// Model the formal 0014 shape, without requiring absent moderation objects.
	// First prove that a partial 0018 removal still fails common C startup.
	exec(t, `DROP SCHEMA c_moderation CASCADE`)
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); err == nil {
		t.Fatal("common C startup accepted partially removed 0018")
	}
	// Remove later prepared-read, tags and edit dependencies in this owned fixture.
	exec(t, `DROP TRIGGER post_search_embedding_state_post ON c_posts.posts;
DROP TRIGGER post_search_embedding_state_content ON c_posts.attempt_contents;
DROP FUNCTION c_posts.refresh_post_search_embedding_state(uuid),c_posts.sync_post_search_embedding_state(),
 c_posts.post_search_vector_text(text,text,text[],text,integer),c_posts.post_search_content_hash(text,text,text[],text,integer),
 c_posts.configure_post_search_vectors(text,text,integer,integer),
 c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea);
DROP TABLE c_posts.post_search_debug_audit,c_posts.post_search_vector_tasks,c_posts.post_search_embeddings,
 c_posts.post_search_embedding_state,c_posts.post_search_vector_settings;
DROP SEQUENCE c_posts.post_search_index_revision_seq;
DROP TRIGGER post_search_document_post ON c_posts.posts;
DROP TRIGGER post_search_document_content ON c_posts.attempt_contents;
DROP FUNCTION c_posts.refresh_post_search_document(uuid),c_posts.sync_post_search_document(),
 c_posts.backfill_post_search_documents(integer),c_posts.validate_post_search_documents(),c_posts.current_post_search_documents(uuid);
DROP TABLE c_posts.post_search_documents,c_posts.post_search_document_state;
DROP TRIGGER post_search_alias_document_post ON c_posts.posts;
DROP TRIGGER post_search_alias_document_content ON c_posts.attempt_contents;
DROP FUNCTION c_posts.refresh_post_search_alias_document(uuid),c_posts.sync_post_search_alias_document(),
 c_posts.backfill_post_search_alias_documents(integer),c_posts.post_search_pinyin(text,boolean);
DROP TABLE c_posts.post_search_feedback_events,c_posts.post_search_alias_documents,
 c_posts.post_search_alias_document_state,c_posts.post_search_dictionary_entries,c_posts.post_search_dictionary_versions,c_posts.post_search_pinyin_chars;
DROP SEQUENCE IF EXISTS c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq;
DROP TRIGGER IF EXISTS post_search_versioned_state_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_versioned_state_content ON c_posts.attempt_contents;
DROP TRIGGER IF EXISTS post_search_comment_task ON c_comments.tasks;
DROP TRIGGER IF EXISTS post_search_comment_attempt ON c_comments.attempts;
DROP TRIGGER IF EXISTS post_search_comment_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_comment_post_content ON c_posts.attempt_contents;
DROP TRIGGER IF EXISTS post_search_ocr_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_ocr_image ON c_posts.images;
DROP TRIGGER IF EXISTS post_search_ocr_edit_media ON c_posts.post_edit_media;
DROP TRIGGER IF EXISTS post_search_ocr_post_content ON c_posts.attempt_contents;
DROP FUNCTION IF EXISTS c_posts.refresh_post_search_versioned_embedding_for_version(text,uuid),
 c_posts.refresh_post_search_versioned_embedding_state(uuid),c_posts.sync_post_search_versioned_embedding_state(),
 c_posts.register_post_search_index_version(text,text,integer,text,integer,text,uuid),
 c_posts.backfill_post_search_versioned_embeddings(text,integer),
 c_posts.commit_post_search_versioned_embedding(text,uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea),
 c_posts.switch_post_search_index_version(text),c_posts.retire_post_search_index_version(text),
 c_posts.record_post_search_index_evaluation(text,text,text,text,text,jsonb,text,boolean,uuid),
 c_posts.import_post_search_versioned_embedding(text,uuid,text,text,integer,text,bytea,bytea,bytea,bytea),
 c_posts.current_post_search_ocr_sources(uuid),c_posts.refresh_post_search_ocr_for_post(uuid),
 c_posts.sync_post_search_ocr_source(),c_posts.commit_post_search_ocr(uuid,uuid,text,bytea,text,text,text,text,integer),
 c_posts.correct_post_search_ocr(uuid,uuid,text,uuid),c_posts.requeue_post_search_ocr(uuid,uuid,text),
 c_posts.backfill_post_search_ocr_tasks(integer),
 c_posts.current_post_search_comment_documents(uuid),c_posts.refresh_post_search_comment_document(uuid),
 c_posts.refresh_post_search_comment_documents_for_post(uuid),c_posts.sync_post_search_comment_document(),
 c_posts.backfill_post_search_comment_documents(integer),c_posts.reset_post_search_comment_document_state();
DROP TABLE IF EXISTS c_posts.post_search_index_evaluations,c_posts.post_search_versioned_backfill_state,
 c_posts.post_search_versioned_vector_tasks,c_posts.post_search_versioned_embedding_state,
 c_posts.post_search_versioned_embeddings,c_posts.post_search_index_versions,
 c_posts.post_search_ocr_backfill_state,c_posts.post_search_ocr_tasks,c_posts.post_search_ocr_documents,
 c_posts.post_search_comment_document_state,c_posts.post_search_comment_documents,
 c_posts.post_search_query_candidates,c_posts.post_search_query_trends;
DROP SEQUENCE IF EXISTS c_posts.post_search_versioned_index_revision_seq,c_posts.post_search_index_evaluations_id_seq;
DROP TRIGGER prepared_feed_channel ON public.channels;
DROP TRIGGER prepared_feed_post ON c_posts.posts;
DROP TRIGGER prepared_feed_content ON c_posts.attempt_contents;
DROP TRIGGER prepared_feed_image ON c_posts.images;
DROP TRIGGER prepared_feed_edit_media ON c_posts.post_edit_media;
DROP FUNCTION c_posts.advance_feed_read_versions();
DROP TABLE c_posts.read_feed_scope_versions,c_posts.read_feed_post_versions;
DROP TRIGGER prepared_read_post ON c_posts.posts;
DROP TRIGGER prepared_read_task ON c_comments.tasks;
DROP TRIGGER advance_search_content_revision ON c_posts.posts;
DROP FUNCTION c_posts.advance_search_content_revision();
DROP TABLE c_posts.search_content_revision;
DROP TRIGGER post_tag_terms_sync ON c_posts.posts;
DROP TRIGGER post_tags_lifecycle ON c_posts.posts;
DROP TRIGGER attempt_tags_immutable ON c_posts.attempt_contents;
DROP TABLE c_posts.post_tag_terms;
ALTER TABLE c_posts.posts DROP COLUMN tag_keys,DROP COLUMN tags;
ALTER TABLE c_posts.attempt_contents DROP COLUMN tags;
DROP FUNCTION c_posts.sync_post_tag_terms(),c_posts.fence_post_tags(),c_posts.fence_attempt_tags(),c_posts.tag_keys(text[]),c_posts.valid_tags(text[]);
DROP TRIGGER fence_post_edit ON c_posts.posts;
DROP FUNCTION c_posts.fence_post_edit();
DROP TABLE c_posts.post_edit_receipts,c_posts.post_edit_media;
ALTER TABLE c_posts.posts DROP COLUMN edit_revision,DROP COLUMN edited_at,
DROP COLUMN edited_title,DROP COLUMN edited_body,DROP COLUMN edited_image_ids;
ALTER TABLE c_comments.tasks DROP COLUMN moderation_hidden;
ALTER TABLE c_posts.posts DROP COLUMN moderation_hidden;
ALTER TABLE public.community_identities DROP COLUMN moderation_rename_required;
UPDATE public.goose_db_version SET version_id=14`)
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); err == nil {
		t.Fatal("pre-avatar schema version accepted")
	}
}

func TestSearchRevisionStartupFencesPostgres(t *testing.T) {
	owner, runtime := moderationStartupLab(t)
	ctx := context.Background()
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); err != nil {
		t.Fatal(err)
	}
	for _, privilege := range []string{"SELECT", "UPDATE"} {
		if _, err := owner.Exec(ctx, "REVOKE "+privilege+" ON c_posts.search_content_revision FROM hnuhole_c_runtime"); err != nil {
			t.Fatal(err)
		}
		if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabasePrivileges) {
			t.Fatal("missing search revision permission admitted", err)
		}
		if _, err := owner.Exec(ctx, "GRANT "+privilege+" ON c_posts.search_content_revision TO hnuhole_c_runtime"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, `ALTER TABLE c_posts.posts DISABLE TRIGGER advance_search_content_revision`); err != nil {
		t.Fatal(err)
	}
	if err := CheckDatabase(ctx, runtime, authprivacyhttp.CommunityService); !errors.Is(err, errDatabaseSchema) {
		t.Fatal("disabled revision trigger admitted", err)
	}
}
