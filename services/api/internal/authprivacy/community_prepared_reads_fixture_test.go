package authprivacy

import "testing"

// removePreparedReadFixture removes feed facts then comment facts from an
// owned newLab database when a test deliberately reconstructs an older schema.
// In particular, dropping c_posts alone leaves the public identity/account
// triggers calling c_comments.advance_read_versions against missing tables.
// This is fixture construction, never a runtime fallback or migration down.
func removePreparedReadFixture(t *testing.T, l *lab) {
	t.Helper()
	removePreparedFeedReadFixture(t, l)
	mustExec(t, l.cp, `DROP TRIGGER prepared_read_post ON c_posts.posts;
DROP TRIGGER prepared_read_task ON c_comments.tasks;
DROP TRIGGER prepared_read_attempt ON c_comments.attempts;
DROP TRIGGER prepared_read_image ON c_comments.images;
DROP TRIGGER prepared_read_like ON c_comments.likes;
DROP TRIGGER prepared_read_identity ON public.community_identities;
DROP TRIGGER prepared_read_account ON c_auth.accounts;
DROP TRIGGER prepared_read_block ON c_posts.blocked_authors;
DROP FUNCTION c_comments.advance_read_versions();
DROP TABLE c_comments.read_scope_versions,c_comments.read_post_versions,c_comments.read_comment_versions,
c_posts.read_identity_versions,c_posts.read_account_versions`)
}

func removePreparedFeedReadFixture(t *testing.T, l *lab) {
	t.Helper()
	removePostSearchDocumentFixture(t, l)
	mustExec(t, l.cp, `DROP TRIGGER prepared_feed_channel ON public.channels;
DROP TRIGGER prepared_feed_post ON c_posts.posts;
DROP TRIGGER prepared_feed_content ON c_posts.attempt_contents;
DROP TRIGGER prepared_feed_image ON c_posts.images;
DROP TRIGGER prepared_feed_edit_media ON c_posts.post_edit_media;
DROP FUNCTION c_posts.advance_feed_read_versions();
DROP TABLE c_posts.read_feed_scope_versions,c_posts.read_feed_post_versions`)
}

func removePostSearchDocumentFixture(t *testing.T, l *lab) {
	t.Helper()
	mustExec(t, l.cp, `DROP TRIGGER IF EXISTS post_search_embedding_state_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_embedding_state_content ON c_posts.attempt_contents;
DROP FUNCTION IF EXISTS c_posts.refresh_post_search_embedding_state(uuid),c_posts.sync_post_search_embedding_state(),
 c_posts.post_search_vector_text(text,text,text[],text,integer),c_posts.post_search_content_hash(text,text,text[],text,integer),
 c_posts.configure_post_search_vectors(text,text,integer,integer),
 c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea);
DROP TABLE IF EXISTS c_posts.post_search_debug_audit,c_posts.post_search_vector_tasks,c_posts.post_search_embeddings,
 c_posts.post_search_embedding_state,c_posts.post_search_vector_settings;
DROP SEQUENCE IF EXISTS c_posts.post_search_index_revision_seq`)
	mustExec(t, l.cp, `DROP TRIGGER IF EXISTS post_search_document_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_document_content ON c_posts.attempt_contents;
DROP FUNCTION IF EXISTS c_posts.refresh_post_search_document(uuid),c_posts.sync_post_search_document(),
 c_posts.backfill_post_search_documents(integer),c_posts.validate_post_search_documents(),c_posts.current_post_search_documents(uuid);
DROP TABLE IF EXISTS c_posts.post_search_documents,c_posts.post_search_document_state`)
	mustExec(t, l.cp, `DROP TRIGGER IF EXISTS post_search_versioned_state_post ON c_posts.posts;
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
DROP SEQUENCE IF EXISTS c_posts.post_search_versioned_index_revision_seq,c_posts.post_search_index_evaluations_id_seq`)
	mustExec(t, l.cp, `DROP TRIGGER IF EXISTS post_search_alias_document_post ON c_posts.posts;
DROP TRIGGER IF EXISTS post_search_alias_document_content ON c_posts.attempt_contents;
DROP FUNCTION IF EXISTS c_posts.refresh_post_search_alias_document(uuid),c_posts.sync_post_search_alias_document(),
 c_posts.backfill_post_search_alias_documents(integer),c_posts.post_search_pinyin(text,boolean);
DROP TABLE IF EXISTS c_posts.post_search_feedback_events,c_posts.post_search_alias_documents,
 c_posts.post_search_alias_document_state,c_posts.post_search_dictionary_entries,c_posts.post_search_dictionary_versions,c_posts.post_search_pinyin_chars;
DROP SEQUENCE IF EXISTS c_posts.post_search_dictionary_version_seq,c_posts.post_search_feedback_events_id_seq`)
}
