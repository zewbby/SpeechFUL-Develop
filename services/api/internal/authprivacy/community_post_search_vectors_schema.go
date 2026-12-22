package authprivacy

import (
	"context"
	"fmt"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// checkPostSearchVectorSchema verifies migration 0060 before any hybrid search
// or vector worker can run. It is intentionally independent of the legacy
// 0049 document index check so both features can be enabled separately.
func (c *Community) checkPostSearchVectorSchema(ctx context.Context) error {
	var ok bool
	if err := c.pool.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM c_posts.post_search_vector_settings WHERE singleton)
 AND NOT EXISTS(SELECT 1 FROM (VALUES
  ('post_search_vector_settings','singleton','boolean'),('post_search_vector_settings','format_version','text'),
  ('post_search_vector_settings','embedding_model','text'),('post_search_vector_settings','dimension','integer'),
  ('post_search_vector_settings','max_code_points','integer'),('post_search_vector_settings','configured','boolean'),('post_search_vector_settings','index_revision','bigint'),
  ('post_search_embedding_state','post_id','uuid'),('post_search_embedding_state','content_hash','text'),
  ('post_search_embedding_state','format_version','text'),
  ('post_search_embeddings','post_id','uuid'),('post_search_embeddings','content_hash','text'),
  ('post_search_embeddings','embedding_model','text'),('post_search_embeddings','dimension','integer'),
  ('post_search_embeddings','embedding','bytea'),('post_search_embeddings','embedding_i8','bytea'),('post_search_embeddings','embedding_i16','bytea'),('post_search_embeddings','sign_bits','bytea'),
  ('post_search_vector_tasks','post_id','uuid'),('post_search_vector_tasks','content_hash','text'),
  ('post_search_vector_tasks','embedding_model','text'),('post_search_vector_tasks','dimension','integer'),
  ('post_search_vector_tasks','format_version','text'),('post_search_vector_tasks','state','text'),
  ('post_search_vector_tasks','attempts','integer'),('post_search_vector_tasks','available_at','timestamp with time zone'),
  ('post_search_vector_tasks','last_error','text'),
  ('post_search_debug_audit','actor_account_id','uuid'),('post_search_debug_audit','query_sha256','text'),
  ('post_search_debug_audit','action','text'),('post_search_debug_audit','detail','jsonb')
 ) req(rel,col,typ) WHERE NOT EXISTS(SELECT 1 FROM pg_attribute a JOIN pg_class r ON r.oid=a.attrelid
   WHERE a.attrelid=to_regclass('c_posts.'||req.rel) AND a.attname=req.col AND a.atttypid=to_regtype(req.typ)
    AND a.attnotnull AND NOT a.attisdropped AND r.relkind='r' AND r.relpersistence='p'))
 AND EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conrelid=to_regclass('c_posts.post_search_embeddings')
   AND k.contype='p' AND k.convalidated AND k.conkey=ARRAY[(SELECT attnum FROM pg_attribute WHERE attrelid=k.conrelid AND attname='post_id')])
 AND EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conrelid=to_regclass('c_posts.post_search_vector_tasks')
   AND k.contype='p' AND k.convalidated AND array_length(k.conkey,1)=4)
 AND EXISTS(SELECT 1 FROM pg_constraint k WHERE k.conrelid=to_regclass('c_posts.post_search_embeddings')
   AND k.contype='c' AND k.convalidated AND pg_get_constraintdef(k.oid) LIKE '%octet_length(embedding)%dimension%4%')
 AND NOT EXISTS(SELECT 1 FROM (VALUES
   ('post_search_embedding_state_post',29),('post_search_embedding_state_content',21)
 ) req(name,mask) WHERE NOT EXISTS(SELECT 1 FROM pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid
   WHERE t.tgrelid IN (to_regclass('c_posts.posts'),to_regclass('c_posts.attempt_contents'))
    AND t.tgname=req.name AND t.tgenabled='O' AND NOT t.tgisinternal AND t.tgtype=req.mask
    AND p.oid='c_posts.sync_post_search_embedding_state()'::regprocedure AND p.prosecdef AND p.proconfig=ARRAY['search_path=pg_catalog']))
 AND EXISTS(SELECT 1 FROM pg_proc p WHERE p.oid='c_posts.configure_post_search_vectors(text,text,integer,integer)'::regprocedure
   AND p.prosecdef AND p.proconfig=ARRAY['search_path=pg_catalog'])
 AND EXISTS(SELECT 1 FROM pg_proc p WHERE p.oid='c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea)'::regprocedure
   AND p.prosecdef AND p.proconfig=ARRAY['search_path=pg_catalog'])
 AND EXISTS(SELECT 1 FROM pg_proc p WHERE p.oid='c_posts.post_search_vector_text(text,text,text[],text,integer)'::regprocedure AND p.provolatile='i')
 AND EXISTS(SELECT 1 FROM pg_proc p WHERE p.oid='c_posts.post_search_content_hash(text,text,text[],text,integer)'::regprocedure AND p.provolatile='i')
 AND EXISTS(SELECT 1 FROM pg_sequence s WHERE s.seqrelid=to_regclass('c_posts.post_search_index_revision_seq'))

`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	if err := c.pool.QueryRow(ctx, `SELECT current_user<>'hnuhole_c_runtime' OR (
 has_table_privilege(current_user,'c_posts.post_search_vector_settings','SELECT')
 AND has_table_privilege(current_user,'c_posts.post_search_embedding_state','SELECT')
 AND has_table_privilege(current_user,'c_posts.post_search_embeddings','SELECT')
 AND has_table_privilege(current_user,'c_posts.post_search_vector_tasks','SELECT')
 AND has_table_privilege(current_user,'c_posts.post_search_vector_tasks','INSERT')
 AND has_table_privilege(current_user,'c_posts.post_search_vector_tasks','DELETE')
 AND has_column_privilege(current_user,'c_posts.post_search_vector_tasks','state','UPDATE')
 AND has_column_privilege(current_user,'c_posts.post_search_vector_tasks','attempts','UPDATE')
 AND has_column_privilege(current_user,'c_posts.post_search_vector_tasks','lease_owner','UPDATE')
 AND has_column_privilege(current_user,'c_posts.post_search_vector_tasks','lease_expires_at','UPDATE')
 AND has_table_privilege(current_user,'c_posts.post_search_debug_audit','INSERT')
 AND NOT has_table_privilege(current_user,'c_posts.post_search_embeddings','INSERT,UPDATE,DELETE')
 AND NOT has_table_privilege(current_user,'c_posts.post_search_vector_settings','INSERT,UPDATE,DELETE')
 AND NOT has_table_privilege(current_user,'c_posts.post_search_vector_tasks','TRUNCATE,TRIGGER')
 AND has_function_privilege(current_user,'c_posts.configure_post_search_vectors(text,text,integer,integer)','EXECUTE')
 AND has_function_privilege(current_user,'c_posts.commit_post_search_embedding(uuid,text,text,integer,text,text,integer,bytea,bytea,bytea,bytea)','EXECUTE')
)`).Scan(&ok); err != nil || !ok {
		return errPostSchema
	}
	return nil
}

// configurePostSearchVectors syncs the application's canonical vector format
// and model binding with the database. A changed value invalidates old vectors
// and enqueues visible posts; an unchanged value is a no-op.
func (c *Community) configurePostSearchVectors(ctx context.Context, cfg searchrelevance.Config) error {
	e := cfg.Effective()
	var changed bool
	if err := c.pool.QueryRow(ctx, `SELECT c_posts.configure_post_search_vectors($1,$2,$3,$4)`,
		e.FormatVersion, e.EmbeddingModel, e.EmbeddingDimension, e.MaxDocumentCodePoints).Scan(&changed); err != nil {
		return fmt.Errorf("configure post search vectors: %w", err)
	}
	return nil
}
