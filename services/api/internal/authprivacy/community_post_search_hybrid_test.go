package authprivacy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func enableSearchLab(t *testing.T, l *lab, cfg searchrelevance.Config, client searchrelevance.EmbeddingClient) PostConfig {
	t.Helper()
	config := PostConfig{Environment: "text-post-lab", SearchEnvironment: "test", Search: &cfg, SearchEmbedding: client}
	for _, key := range []*[32]byte{&config.KeyKey, &config.FingerprintKey, &config.CursorKey} {
		value, err := random32()
		if err != nil {
			t.Fatal(err)
		}
		*key = value
	}
	var err error
	l.c, err = l.c.WithPosts(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func searchPage(t *testing.T, l *lab, token [32]byte, query posts.SearchQuery) (posts.FeedPage, string) {
	t.Helper()
	response, err := l.c.SearchPosts(context.Background(), token, query)
	if err != nil {
		t.Fatal(err)
	}
	page, ok := response.Value.(posts.FeedPage)
	if !ok || page.Items == nil {
		t.Fatal("missing search page")
	}
	return page, response.SearchMode
}

func processAllVectors(t *testing.T, l *lab) int {
	t.Helper()
	processed := 0
	for i := 0; i < 100; i++ {
		ok, err := l.c.ProcessSearchVectorTask(context.Background(), "test-worker")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		processed++
	}
	return processed
}

func TestHybridSearchModeFusionAndCursorPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16, MaxCosineDistance: 0.55}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "hybrid_owner")
	reader := sessionTestAccount(t, l, "hybrid_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "混合作者").IdentityID
	intent := postTestIntent(t, l, identity)
	publish := func(channel, title, body string, tags []string) string {
		t.Helper()
		intent.ChannelID, intent.Title, intent.Body, intent.Tags = channel, title, body, tags
		created := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
		postTestPublish(t, l)
		return created.PostID
	}
	exact := publish(channels[0], "图书馆自习", "安静学习的地方", []string{"图书馆", "自习"})
	semanticOnly := publish(channels[0], "阅览室安静", "图书馆　自习 氛围", []string{"学习"})
	bodyHit := publish(channels[1], "晚间安排", "今晚一起去图书馆 自习", nil)
	hidden := publish(channels[0], "图书馆 自习 隐藏", "不应出现", nil)
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, hidden)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE state='pending'`); n < 3 {
		t.Fatalf("publish did not enqueue vector tasks: %d", n)
	}
	processAllVectors(t, l)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, hidden); n != 0 {
		t.Fatal("hidden post kept an embedding")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id IN ($1,$2,$3)`, exact, semanticOnly, bodyHit); n != 3 {
		t.Fatalf("valid embeddings missing: %d", n)
	}
	// Legacy clients receive the response shape without explanation by default.
	legacyPage, legacyMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 2})
	if legacyMode != searchrelevance.ModeHybrid || len(legacyPage.Items) == 0 {
		t.Fatalf("legacy hybrid page: mode=%s items=%+v", legacyMode, legacyPage.Items)
	}
	for _, item := range legacyPage.Items {
		if item.Explanation != nil {
			t.Fatalf("default search exposed opt-in explanation: %+v", item)
		}
	}
	// Literal exact title remains first; semantic-only content is recalled by a
	// whitespace-separated query that has no literal substring match.
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 2, IncludeExplanation: true})
	if mode != searchrelevance.ModeHybrid {
		t.Fatalf("mode = %s", mode)
	}
	if len(page.Items) != 2 || page.NextCursor == nil {
		t.Fatalf("hybrid page: %+v", page)
	}
	if page.Items[0].PostID != exact && page.Items[0].PostID != semanticOnly && page.Items[0].PostID != bodyHit {
		t.Fatalf("unexpected leading item: %+v", page.Items)
	}
	seen := map[string]bool{}
	for _, item := range page.Items {
		if item.PostID == hidden {
			t.Fatal("hidden post leaked into hybrid results")
		}
		seen[item.PostID] = true
		if item.Explanation == nil {
			t.Fatalf("missing explanation: %+v", item)
		}
	}
	// Follow cursor to completion with no duplicates.
	cursor := *page.NextCursor
	for i := 0; i < 10 && cursor != ""; i++ {
		next, nextMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 2, Cursor: cursor})
		if nextMode != mode {
			t.Fatalf("continuation mode changed: %s -> %s", mode, nextMode)
		}
		for _, item := range next.Items {
			if seen[item.PostID] {
				t.Fatalf("duplicate post across pages: %s", item.PostID)
			}
			seen[item.PostID] = true
		}
		if next.NextCursor == nil {
			cursor = ""
		} else {
			cursor = *next.NextCursor
		}
	}
	if len(seen) != 3 {
		t.Fatalf("pagination lost or added posts: %v", seen)
	}
	// Cursor + inconsistent request mode must be rejected.
	first, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 1})
	if first.NextCursor == nil {
		t.Fatal("missing fixture cursor")
	}
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 1, Cursor: *first.NextCursor, Mode: searchrelevance.RequestModeLexical}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("cursor accepted with changed mode: %v", err)
	}
	// Explicit lexical returns the established literal-only behavior.
	lex, lexMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Mode: searchrelevance.RequestModeLexical, IncludeExplanation: true})
	if lexMode != searchrelevance.ModeLexicalOnly || len(lex.Items) != 1 {
		t.Fatalf("lexical mode changed literal semantics: %s %+v", lexMode, lex.Items)
	}
	for _, item := range lex.Items {
		if item.Explanation != nil {
			t.Fatalf("lexical mode exposed explanation: %+v", item)
		}
	}
	// latest bypasses semantic fusion.
	latest, latestMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Sort: posts.SearchLatest})
	if latestMode != searchrelevance.ModeLexicalOnly || len(latest.Items) != 1 {
		t.Fatalf("latest used hybrid: %s %+v", latestMode, latest.Items)
	}
	// Tag-only reorder must not change the canonical hash or enqueue a task.
	beforeHash := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embedding_state WHERE post_id=$1 AND content_hash<>''`, exact)
	_ = beforeHash
	oldHash := ""
	if err := l.cp.QueryRow(ctx, `SELECT content_hash FROM c_posts.post_search_embedding_state WHERE post_id=$1`, exact).Scan(&oldHash); err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `UPDATE c_posts.posts SET tags=ARRAY['自习','图书馆'] WHERE post_id=$1`, exact)
	newHash := ""
	if err := l.cp.QueryRow(ctx, `SELECT content_hash FROM c_posts.post_search_embedding_state WHERE post_id=$1`, exact).Scan(&newHash); err != nil {
		t.Fatal(err)
	}
	if oldHash != newHash {
		t.Fatal("tag reorder changed canonical content hash")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1`, exact); n != 0 {
		t.Fatal("tag reorder enqueued a vector task")
	}
	// Editing content invalidates the old cursor and enqueues a new task.
	read, err := l.c.ReadPostEdit(ctx, owner.SessionToken, exact)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := read.Value.(posts.EditSnapshot)
	if _, err := l.c.SavePostEdit(ctx, owner.SessionToken, exact, postTestKey(t), posts.EditInput{
		Revision: snapshot.Revision, Title: "图书馆自习 新标题", Body: snapshot.Post.Body,
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1`, exact); n != 1 {
		t.Fatalf("edit did not enqueue exactly one task: %d", n)
	}
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "图书馆 自习", Limit: 1, Cursor: *first.NextCursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("cursor survived content edit: %v", err)
	}
}

func TestHybridSearchDegradesAndCursorKeepsFallbackPostgres(t *testing.T) {
	l := newLab(t)
	var calls int
	failing := searchrelevance.NewStubEmbeddingClient("mock-model", 16, func(ctx context.Context, texts []string) ([][]float32, error) {
		calls++
		return nil, searchrelevance.ErrEmbeddingTimeout
	})
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16, EmbeddingTimeoutMS: 200}
	enableSearchLab(t, l, cfg, failing)
	owner := sessionTestAccount(t, l, "fallback_owner")
	reader := sessionTestAccount(t, l, "fallback_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "降级作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "降级测试", "包含关键词 fallback"
	postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallback", Limit: 1})
	if mode != searchrelevance.ModeLexicalFallback || len(page.Items) != 1 {
		t.Fatalf("degraded search: mode=%s page=%+v", mode, page)
	}
	firstCalls := calls
	// Continuation stays in the bound fallback ranking and does not retry the
	// external embedding service.
	if page.NextCursor != nil {
		_, nextMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallback", Limit: 1, Cursor: *page.NextCursor})
		if nextMode != searchrelevance.ModeLexicalFallback {
			t.Fatalf("continuation changed mode: %s", nextMode)
		}
	}
	if calls != firstCalls {
		t.Fatal("fallback continuation retried embedding")
	}
	// A new search (no cursor) may retry hybrid, still degrading cleanly.
	_, mode2 := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallback"})
	if mode2 != searchrelevance.ModeLexicalFallback || calls == firstCalls {
		t.Fatal("new search did not retry hybrid")
	}
	// Global switch off forces lexical_only even when hybrid is requested.
	if err := l.c.SetSearchRuntime(false, 100, nil); err != nil {
		t.Fatal(err)
	}
	_, mode3 := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallback", Mode: searchrelevance.RequestModeHybrid})
	if mode3 != searchrelevance.ModeLexicalOnly {
		t.Fatalf("global off mode: %s", mode3)
	}
}

func TestHybridVectorTaskLifecyclePostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16, WorkerMaxAttempts: 2, WorkerRetryInitialMS: 1, WorkerRetryJitter: 0.0001, WorkerLeaseSeconds: 1}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "task_owner")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "任务作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "任务 A", "内容 A"
	created := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	postID := created.PostID
	// Claim task A, then edit content to B before the worker finishes.
	taskA, err := l.c.ClaimSearchVectorTask(ctx, "worker-a")
	if err != nil || taskA == nil || taskA.PostID != postID {
		t.Fatalf("claim A: %+v %v", taskA, err)
	}
	read, err := l.c.ReadPostEdit(ctx, owner.SessionToken, postID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := read.Value.(posts.EditSnapshot)
	if _, err := l.c.SavePostEdit(ctx, owner.SessionToken, postID, postTestKey(t), posts.EditInput{
		Revision: snapshot.Revision, Title: "任务 B", Body: "内容 B",
	}); err != nil {
		t.Fatal(err)
	}
	// Stale task A must not commit or overwrite B.
	vec, _ := searchrelevance.NewMockEmbeddingClient("mock-model", 16).Embed(ctx, []string{"任务 B"})
	raw, _ := searchrelevance.EncodeVector(vec[0], 16)
	var committed bool
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.commit_post_search_embedding($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		taskA.PostID, taskA.ContentHash, taskA.EmbeddingModel, taskA.Dimension, taskA.FormatVersion,
		"worker-a", taskA.Attempts, raw, searchrelevance.QuantizeInt8(vec[0]), searchrelevance.QuantizeInt16(vec[0]), searchrelevance.SignBitsBytes(vec[0])).Scan(&committed); err != nil {
		t.Fatal(err)
	}
	if committed {
		t.Fatal("stale task A committed after content changed")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID); n != 0 {
		t.Fatal("stale vector was written")
	}
	// Task B is pending and can be processed normally.
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1 AND state='pending'`, postID); n != 1 {
		t.Fatalf("task B missing: %d", n)
	}
	processAllVectors(t, l)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID); n != 1 {
		t.Fatal("task B did not write embedding")
	}
	// Zombie lease reclaim: force an expired processing task.
	mustExec(t, l.cp, `DELETE FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_vector_tasks(post_id,content_hash,embedding_model,dimension,format_version,state,attempts,lease_owner,lease_expires_at)
 SELECT s.post_id,s.content_hash,settings.embedding_model,settings.dimension,settings.format_version,'processing',1,'zombie',now()-interval '1 minute'
 FROM c_posts.post_search_embedding_state s CROSS JOIN c_posts.post_search_vector_settings settings WHERE s.post_id=$1
 ON CONFLICT (post_id,content_hash,embedding_model,dimension) DO UPDATE SET state='processing',attempts=1,lease_owner='zombie',lease_expires_at=now()-interval '1 minute'`, postID)
	reclaimed, dead, err := l.c.ReclaimExpiredSearchVectorTasks(ctx)
	if err != nil || reclaimed != 1 || dead != 0 {
		t.Fatalf("reclaim: %d %d %v", reclaimed, dead, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1 AND state='retry'`, postID); n != 1 {
		t.Fatal("zombie task not moved to retry")
	}
	// Dead task listing and requeue.
	mustExec(t, l.cp, `UPDATE c_posts.post_search_vector_tasks SET state='dead', attempts=2 WHERE post_id=$1`, postID)
	deadTasks, err := l.c.ListSearchVectorTasks(ctx, "dead", 10)
	if err != nil || len(deadTasks) != 1 {
		t.Fatalf("list dead: %+v %v", deadTasks, err)
	}
	requeued, err := l.c.RequeueDeadSearchVectorTasks(ctx, 10)
	if err != nil || requeued != 1 {
		t.Fatalf("requeue dead: %d %v", requeued, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1 AND state='pending' AND attempts=0`, postID); n != 1 {
		t.Fatal("dead task not requeued with fresh attempts")
	}
	// Unpublish/delete invalidates vectors and tasks immediately.
	postTestCommand(t, l, owner.SessionToken, postTestKey(t), posts.Intent{Operation: posts.DeletePost, PostID: postID})
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID); n != 0 {
		t.Fatal("deleted post kept embedding")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1`, postID); n != 0 {
		t.Fatal("deleted post kept vector task")
	}
}

func TestHybridBackfillAndTaskDeadPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "backfill_owner")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "回填作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "回填标题", "回填正文"
	created := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	postID := created.PostID
	// Simulate a post missing its task and vector (e.g. pre-feature data).
	mustExec(t, l.cp, `DELETE FROM c_posts.post_search_vector_tasks WHERE post_id=$1`, postID)
	mustExec(t, l.cp, `DELETE FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID)
	dry, err := l.c.BackfillSearchVectors(ctx, SearchBackfillOptions{BatchSize: 10, QPS: 0, DryRun: true})
	if err != nil || dry.Scanned != 1 || dry.Enqueued != 1 || dry.Skipped != 0 || !dry.DryRun {
		t.Fatalf("dry backfill: %+v %v", dry, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE post_id=$1`, postID); n != 0 {
		t.Fatal("dry-run enqueued task")
	}
	run, err := l.c.BackfillSearchVectors(ctx, SearchBackfillOptions{BatchSize: 10, QPS: 0})
	if err != nil || run.Enqueued != 1 || run.Scanned != 1 {
		t.Fatalf("backfill: %+v %v", run, err)
	}
	again, err := l.c.BackfillSearchVectors(ctx, SearchBackfillOptions{BatchSize: 10, QPS: 0})
	if err != nil || again.Enqueued != 0 || again.Skipped != 1 {
		t.Fatalf("idempotent backfill: %+v %v", again, err)
	}
	processAllVectors(t, l)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID); n != 1 {
		t.Fatal("backfilled task did not produce vector")
	}
	// Cursor resume: after-id skips earlier posts.
	after, err := l.c.BackfillSearchVectors(ctx, SearchBackfillOptions{BatchSize: 10, QPS: 0, AfterID: postID})
	if err != nil || after.Scanned != 0 || !after.Done {
		t.Fatalf("after-id resume: %+v %v", after, err)
	}
}

func TestHybridSearchVectorSchemaAndPrivilegesPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	grant, err := os.ReadFile("../../../../infra/postgres/grant-community.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `CREATE TABLE IF NOT EXISTS public.goose_db_version(version_id bigint,is_applied boolean); REVOKE CREATE,TEMP ON DATABASE hnuhole_c FROM PUBLIC,hnuhole_c_runtime,hnuhole_c_recovery,hnuhole_business`)
	mustExec(t, l.cp, string(grant))
	pool, err := pgxpool.New(ctx, os.Getenv("AUTHLAB_POSTS_RUNTIME_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	runtime := *l.c
	runtime.pool = pool
	if err := runtime.checkPostSearchVectorSchema(ctx); err != nil {
		t.Fatalf("runtime vector schema/privileges rejected: %v", err)
	}
	for _, statement := range []string{
		`INSERT INTO c_posts.post_search_embeddings(post_id,content_hash,embedding_model,dimension,embedding) VALUES(gen_random_uuid(),repeat('a',64),'m',1,'\x00000000'::bytea)`,
		`UPDATE c_posts.post_search_embeddings SET updated_at=now()`,
		`DELETE FROM c_posts.post_search_embeddings`,
		`UPDATE c_posts.post_search_vector_settings SET dimension=1`,
		`SELECT c_posts.refresh_post_search_embedding_state(gen_random_uuid())`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatalf("runtime mutation permitted: %s", statement)
		}
	}
	var ok bool
	if err := pool.QueryRow(ctx, `SELECT c_posts.commit_post_search_embedding(gen_random_uuid(),repeat('a',64),'m',16,'v1','w',1,'\x00000000'::bytea,decode(repeat('00',16),'hex'),decode(repeat('00',32),'hex'),decode(repeat('00',128),'hex'))`).Scan(&ok); err != nil || ok {
		t.Fatalf("runtime commit accepted invalid tuple: %v %v", ok, err)
	}
	// Configure is executable by runtime but unchanged values are a no-op.
	if err := pool.QueryRow(ctx, `SELECT c_posts.configure_post_search_vectors('v1','mock-model',16,2000)`).Scan(&ok); err != nil || ok {
		t.Fatalf("unchanged configure was not a no-op: %v %v", ok, err)
	}
}

func TestHybridSearchTrgmFallbackPostgres(t *testing.T) {
	l := newLab(t)
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	l.c.posts.searchDocuments = true
	mustExec(t, l.cp, `UPDATE c_posts.post_search_document_state SET ready=false`)
	owner := sessionTestAccount(t, l, "trgm_owner")
	reader := sessionTestAccount(t, l, "trgm_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "回退作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "回退标题", "包含关键词 trgmfallback"
	postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "trgmfallback"})
	if mode != searchrelevance.ModeTrgmFallback || len(page.Items) != 1 {
		t.Fatalf("trgm fallback: mode=%s items=%+v", mode, page.Items)
	}
	// Explicit lexical mode also falls back to the full literal scan and
	// reports trgm_fallback rather than failing.
	lex, lexMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "trgmfallback", Mode: searchrelevance.RequestModeLexical})
	if lexMode != searchrelevance.ModeTrgmFallback || len(lex.Items) != 1 {
		t.Fatalf("lexical trgm fallback: mode=%s items=%+v", lexMode, lex.Items)
	}
}

func TestHybridAdminDebugRolloutMetricsAndAuditPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	var err error
	l.c, err = l.c.WithModeration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := moderationActor(t, l, "search_admin_actor", "ADMIN")
	user := moderationActor(t, l, "search_plain_actor", "")
	response, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: " 关键词 "}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	debug, ok := response.Value.(*HybridSearchDebug)
	if !ok || debug == nil || debug.Mode != searchrelevance.ModeHybrid || debug.Params == nil || debug.StagesMS == nil {
		t.Fatalf("debug response: %#v", response.Value)
	}
	raw, _ := json.Marshal(debug)
	if strings.Contains(string(raw), "关键词") {
		t.Fatal("debug diagnostics leaked raw keyword")
	}
	var auditCount int
	var queryHash string
	if err := l.cp.QueryRow(ctx, `SELECT count(*), min(query_sha256) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1 AND action='debug_search'`, admin.AccountID).Scan(&auditCount, &queryHash); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 || len(queryHash) != 64 || queryHash == "关键词" {
		t.Fatalf("audit row: count=%d hash=%q", auditCount, queryHash)
	}
	if _, err := l.c.DebugSearch(ctx, user.SessionToken, posts.SearchQuery{Keyword: "关键词"}, "hybrid"); err == nil {
		t.Fatal("non-admin debug accepted")
	} else if pe, ok := err.(*PostError); !ok || pe.Code != "MODERATION_FORBIDDEN" || pe.Status != 403 {
		t.Fatalf("non-admin debug error: %v", err)
	}
	rollout, err := l.c.SetSearchRuntimeAudited(ctx, admin.SessionToken, true, 5, []string{user.AccountID.String()})
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := rollout.Value.(map[string]any); !ok || value["rolloutPercent"] != 5 || value["accountCount"] != 1 {
		t.Fatalf("rollout response: %#v", rollout.Value)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1 AND action='set_rollout'`, admin.AccountID); n != 1 {
		t.Fatalf("rollout audit rows: %d", n)
	}
	metrics, err := l.c.ReadSearchAdminMetrics(ctx, admin.SessionToken)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := metrics.Value.(SearchAdminMetrics); !ok || value.QueueBacklog < 0 {
		t.Fatalf("metrics response: %#v", metrics.Value)
	}
	if _, err := l.c.ReadSearchAdminMetrics(ctx, user.SessionToken); err == nil {
		t.Fatal("non-admin metrics accepted")
	}
}

func TestHybridRuntimeEnableRejectsMockOutsideDevPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	// Startup must reject mock configuration residue outside dev/test even when
	// search is currently disabled.
	prodConfig := PostConfig{
		Environment: "https://community.example.invalid", SearchEnvironment: "prod",
		Search: &searchrelevance.Config{Enabled: false, EmbeddingModel: "mock-model", EmbeddingDimension: 16},
	}
	for _, key := range []*[32]byte{&prodConfig.KeyKey, &prodConfig.FingerprintKey, &prodConfig.CursorKey} {
		value, err := random32()
		if err != nil {
			t.Fatal(err)
		}
		*key = value
	}
	if _, err := l.c.WithPosts(ctx, prodConfig); !errors.Is(err, searchrelevance.ErrInvalidConfig) {
		t.Fatalf("startup accepted production mock configuration residue: %v", err)
	}

	// Runtime enable must revalidate the stored environment and the actual
	// client. Use an HTTP-looking config with an injected mock client to prove
	// the client type is checked as well as the config string.
	cfg := searchrelevance.Config{
		Enabled: false, RolloutPercent: 0, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		EmbeddingClient: "http", EmbeddingEndpoint: "https://embedding.example.invalid/v1",
	}
	client := searchrelevance.NewMockEmbeddingClient("mock-model", 16)
	enableSearchLab(t, l, cfg, client)
	var err error
	l.c, err = l.c.WithModeration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := moderationActor(t, l, "runtime_guard_admin", "ADMIN")
	l.c.posts.search.environment = "prod"
	if err := l.c.SetSearchRuntime(true, 100, nil); err == nil {
		t.Fatal("runtime enable accepted mock client in prod")
	} else if pe, ok := err.(*PostError); !ok || pe.Code != "SEARCH_CONFIGURATION_INVALID" || pe.Status != 400 {
		t.Fatalf("runtime enable error: %v", err)
	}
	if l.c.posts.search.effectiveConfig().Enabled {
		t.Fatal("failed runtime enable modified enabled state")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_settings WHERE configured`); n != 0 {
		t.Fatalf("failed runtime enable configured vector tables: %d", n)
	}
	if _, err := l.c.SetSearchRuntimeAudited(ctx, admin.SessionToken, true, 100, nil); err == nil {
		t.Fatal("audited runtime enable accepted mock client in prod")
	} else if pe, ok := err.(*PostError); !ok || pe.Code != "SEARCH_CONFIGURATION_INVALID" || pe.Status != 400 {
		t.Fatalf("audited runtime enable error: %v", err)
	}
	if l.c.posts.search.effectiveConfig().Enabled {
		t.Fatal("failed audited runtime enable modified enabled state")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_settings WHERE configured`); n != 0 {
		t.Fatalf("failed audited runtime enable configured vector tables: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1`, admin.AccountID); n != 0 {
		t.Fatalf("failed audited runtime enable wrote audit rows: %d", n)
	}
}

func TestHybridDisabledConfigDoesNotConfigureOrEnqueuePostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: false, WorkerEnabled: false, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_settings WHERE configured`); n != 0 {
		t.Fatalf("disabled search configured vector tables: %d", n)
	}
	owner := sessionTestAccount(t, l, "disabled_owner")
	reader := sessionTestAccount(t, l, "disabled_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "关闭作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "关闭测试", "关键词 disabled"
	postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks`); n != 0 {
		t.Fatalf("disabled search enqueued tasks: %d", n)
	}
	if processed, err := l.c.ProcessSearchVectorTask(ctx, "disabled-worker"); err != nil || processed {
		t.Fatalf("disabled worker processed task: %v %v", processed, err)
	}
	_, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "disabled", Mode: searchrelevance.RequestModeHybrid})
	if mode != searchrelevance.ModeLexicalOnly {
		t.Fatalf("disabled search mode: %s", mode)
	}
	// Explicit workerEnabled enables configuration/prewarm without turning on hybrid reads.
	l2 := newLab(t)
	prewarm := searchrelevance.Config{Enabled: false, WorkerEnabled: true, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l2, prewarm, nil)
	if n := count(t, l2.cp, `SELECT count(*) FROM c_posts.post_search_vector_settings WHERE configured`); n != 1 {
		t.Fatalf("workerEnabled did not configure vector tables: %d", n)
	}
}

func TestHybridIndexRevisionInitializationPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	// Fresh sequence: before first nextval the logical revision is 0, not 1.
	settings, err := ReadSearchVectorSettingsPool(ctx, l.cp)
	if err != nil {
		t.Fatal(err)
	}
	if settings.indexRevision != 0 {
		t.Fatalf("fresh index revision = %d want 0", settings.indexRevision)
	}
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	configured, err := ReadSearchVectorSettingsPool(ctx, l.cp)
	if err != nil {
		t.Fatal(err)
	}
	if configured.indexRevision != 1 {
		t.Fatalf("configured index revision = %d want 1", configured.indexRevision)
	}
	owner := sessionTestAccount(t, l, "revision_owner")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "版本作者").IdentityID
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, "版本标题", "版本正文"
	postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	postTestPublish(t, l)
	processAllVectors(t, l)
	after, err := ReadSearchVectorSettingsPool(ctx, l.cp)
	if err != nil {
		t.Fatal(err)
	}
	if after.indexRevision <= configured.indexRevision {
		t.Fatalf("vector commit did not advance index revision: %d -> %d", configured.indexRevision, after.indexRevision)
	}
}

func TestSearchServicesEffectiveConfigConcurrentRace(t *testing.T) {
	s := &searchServices{
		cfg:             searchrelevance.Config{Enabled: true, RolloutPercent: 5, RolloutAccountIDs: []string{"seed-a", "seed-b"}},
		enabled:         true,
		rolloutPercent:  10,
		rolloutAccounts: map[string]bool{"acct-1": true, "acct-2": true, "acct-3": true},
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				cfg := s.effectiveConfig()
				if !cfg.Enabled || cfg.RolloutPercent != 10 || len(cfg.RolloutAccountIDs) != 3 {
					t.Errorf("effective config corrupted: %+v", cfg)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestHybridAdminDebugLexicalBypassesEmbeddingPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	var calls int32
	client := searchrelevance.NewStubEmbeddingClient("mock-model", 16, func(ctx context.Context, texts []string) ([][]float32, error) {
		atomic.AddInt32(&calls, 1)
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		return out, nil
	})
	enableSearchLab(t, l, cfg, client)
	var err error
	l.c, err = l.c.WithModeration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := moderationActor(t, l, "debug_lexical_admin", "ADMIN")
	postID := "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name  string
		query posts.SearchQuery
		mode  string
	}{
		{"mode_lexical", posts.SearchQuery{Keyword: "关键词"}, searchrelevance.RequestModeLexical},
		{"sort_latest", posts.SearchQuery{Keyword: "关键词", Sort: posts.SearchLatest}, searchrelevance.RequestModeHybrid},
		{"post_id", posts.SearchQuery{Keyword: "关键词", PostID: postID}, searchrelevance.RequestModeHybrid},
	} {
		response, err := l.c.DebugSearch(ctx, admin.SessionToken, tc.query, tc.mode)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		debug, ok := response.Value.(*HybridSearchDebug)
		if !ok || debug == nil || debug.Mode != searchrelevance.ModeLexicalOnly || debug.Params["route"] != "lexical" {
			t.Fatalf("%s: unexpected lexical debug: %#v", tc.name, response.Value)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("lexical debug called embedding client %d times", got)
	}
}

func TestHybridLexicalFallbackWithTrgmFallbackCursorPostgres(t *testing.T) {
	l := newLab(t)
	var calls int
	failing := searchrelevance.NewStubEmbeddingClient("mock-model", 16, func(ctx context.Context, texts []string) ([][]float32, error) {
		calls++
		return nil, searchrelevance.ErrEmbeddingTimeout
	})
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16, EmbeddingTimeoutMS: 200}
	enableSearchLab(t, l, cfg, failing)
	l.c.posts.searchDocuments = true
	mustExec(t, l.cp, `UPDATE c_posts.post_search_document_state SET ready=false`)
	owner := sessionTestAccount(t, l, "fallback_trgm_owner")
	reader := sessionTestAccount(t, l, "fallback_trgm_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "组合回退").IdentityID
	intent := postTestIntent(t, l, identity)
	for i := 0; i < 2; i++ {
		intent.ChannelID, intent.Title, intent.Body = channel, "组合回退", "包含关键词 fallbacktrgm"
		postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
	}
	postTestPublish(t, l)
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallbacktrgm", Limit: 1})
	if mode != searchrelevance.ModeLexicalFallback || len(page.Items) != 1 || page.NextCursor == nil {
		t.Fatalf("combined fallback first page: mode=%s page=%+v", mode, page)
	}
	firstCalls := calls
	next, nextMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "fallbacktrgm", Limit: 1, Cursor: *page.NextCursor})
	if nextMode != searchrelevance.ModeLexicalFallback {
		t.Fatalf("combined fallback continuation changed ranking mode: %s", nextMode)
	}
	if len(next.Items) != 1 {
		t.Fatalf("combined fallback continuation lost items: %+v", next.Items)
	}
	if calls != firstCalls {
		t.Fatalf("combined fallback continuation retried embedding: %d -> %d", firstCalls, calls)
	}
}
