package authprivacy

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func publishReviewPost(t *testing.T, l *lab, ownerToken [32]byte, identity uuid.UUID, channel, title, body string) string {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body = channel, title, body
	created := postTestCommand(t, l, ownerToken, postTestKey(t), intent)
	if created.State != "ACCEPTED" {
		t.Fatalf("review fixture post rejected: state=%s code=%s", created.State, created.ErrorCode)
	}
	postTestPublish(t, l)
	return created.PostID
}

func TestHybridWorkerBudgetDeferralDoesNotConsumeAttemptsPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		WorkerMaxAttempts: 1, WorkerRetryInitialMS: 1, WorkerRetryJitter: 0.0001,
		EmbeddingGlobalQPS: 1, EmbeddingAccountQPS: 1,
	}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "budget_owner")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "预算作者").IdentityID
	for i := 0; i < 2; i++ {
		publishReviewPost(t, l, owner.SessionToken, identity, channel, "预算标题", "预算正文")
	}
	processed, err := l.c.ProcessSearchVectorTask(ctx, "budget-worker")
	if err != nil || !processed {
		t.Fatalf("first worker task: processed=%v err=%v", processed, err)
	}
	processed, err = l.c.ProcessSearchVectorTask(ctx, "budget-worker")
	if err != nil || !processed {
		t.Fatalf("second worker task claim: processed=%v err=%v", processed, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE state='pending' AND attempts=0 AND last_error='budget_exhausted'`); n != 1 {
		t.Fatalf("budget rejection did not defer without attempts: pending=%d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks WHERE state='dead'`); n != 0 {
		t.Fatalf("budget rejection marked dead tasks: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings`); n != 1 {
		t.Fatalf("unexpected embeddings after deferral: %d", n)
	}
	l.c.RefreshSearchVectorMetrics(ctx)
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.TaskDead != 0 {
		t.Fatalf("dead gauge after budget deferral: %d", snap.TaskDead)
	}
	// Wait for the one-second global budget window and the 250ms deferral.
	time.Sleep(1100 * time.Millisecond)
	processed, err = l.c.ProcessSearchVectorTask(ctx, "budget-worker")
	if err != nil || !processed {
		t.Fatalf("deferred task retry: processed=%v err=%v", processed, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings`); n != 2 {
		t.Fatalf("deferred task did not commit: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_vector_tasks`); n != 0 {
		t.Fatalf("tasks remain after processing: %d", n)
	}
}

func TestHybridRuntimeZeroRolloutAndPrewarmGuardPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: false, WorkerEnabled: false, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	var err error
	l.c, err = l.c.WithModeration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := moderationActor(t, l, "zero_rollout_admin", "ADMIN")
	owner := sessionTestAccount(t, l, "zero_owner")
	reader := sessionTestAccount(t, l, "zero_reader")
	other := sessionTestAccount(t, l, "zero_other_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "零灰度作者").IdentityID
	publishReviewPost(t, l, owner.SessionToken, identity, channel, "零灰度标题", "包含关键词 zerorollout")
	// Unconfigured vector settings must reject audited enable with 409 and no
	// audit/state mutation (long configure RPC is not run inside the C Gate).
	if _, err := l.c.SetSearchRuntimeAudited(ctx, admin.SessionToken, true, 100, nil); err == nil {
		t.Fatal("audited enable accepted unconfigured vector settings")
	} else if pe, ok := err.(*PostError); !ok || pe.Code != "SEARCH_NOT_PREWARMED" || pe.Status != 409 {
		t.Fatalf("audited prewarm error: %v", err)
	}
	if l.c.posts.search.effectiveConfig().Enabled {
		t.Fatal("failed audited enable changed state")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1`, admin.AccountID); n != 0 {
		t.Fatalf("failed audited enable wrote audit rows: %d", n)
	}
	// Explicit zero percent must stay zero: nobody is eligible without allowlist.
	if err := l.c.SetSearchRuntime(true, 0, nil); err != nil {
		t.Fatal(err)
	}
	eff := l.c.posts.search.effectiveConfig()
	if !eff.Enabled || eff.RolloutPercent != 0 {
		t.Fatalf("runtime zero rollout mutated: %+v", eff)
	}
	if _, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "zerorollout", Mode: searchrelevance.RequestModeHybrid}); mode != searchrelevance.ModeLexicalOnly {
		t.Fatalf("zero rollout served hybrid: %s", mode)
	}
	if searchrelevance.EligibleForHybrid(eff, reader.AccountID.String()) || len(eff.RolloutAccountIDs) != 0 {
		t.Fatal("zero rollout must have no implicit eligible accounts")
	}
	// With an allowlist, only the allowlisted account is eligible at 0%.
	if err := l.c.SetSearchRuntime(true, 0, []string{reader.AccountID.String()}); err != nil {
		t.Fatal(err)
	}
	if _, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "zerorollout", Mode: searchrelevance.RequestModeHybrid}); mode != searchrelevance.ModeHybrid {
		t.Fatalf("allowlisted account not hybrid at zero percent: %s", mode)
	}
	if _, mode := searchPage(t, l, other.SessionToken, posts.SearchQuery{Keyword: "zerorollout", Mode: searchrelevance.RequestModeHybrid}); mode != searchrelevance.ModeLexicalOnly {
		t.Fatalf("non-allowlisted account hybrid at zero percent: %s", mode)
	}
}

func TestHybridEmbeddingSettingsMismatchDegradesLexicalPostgres(t *testing.T) {
	l := newLab(t)
	var calls int
	client := searchrelevance.NewStubEmbeddingClient("mock-model", 16, func(ctx context.Context, texts []string) ([][]float32, error) {
		calls++
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		return out, nil
	})
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, client)
	owner := sessionTestAccount(t, l, "mismatch_owner")
	reader := sessionTestAccount(t, l, "mismatch_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "错配作者").IdentityID
	publishReviewPost(t, l, owner.SessionToken, identity, channel, "错配标题", "包含关键词 mismatchword")
	mustExec(t, l.cp, `UPDATE c_posts.post_search_vector_settings SET embedding_model='other-model'`)
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "mismatchword", Mode: searchrelevance.RequestModeHybrid})
	if mode != searchrelevance.ModeLexicalFallback || len(page.Items) != 1 {
		t.Fatalf("settings mismatch did not degrade: mode=%s items=%+v", mode, page.Items)
	}
	if calls != 0 {
		t.Fatalf("settings mismatch called embedding client %d times", calls)
	}
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.DegradedReason["embedding_config_mismatch"] == 0 {
		t.Fatalf("missing mismatch degradation metric: %+v", snap.DegradedReason)
	}
}

func TestHybridDeletePostAdvancesRevisionAndSnapshotExcludesPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "delete_rev_owner2")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "删除快照二").IdentityID
	postID := publishReviewPost(t, l, owner.SessionToken, identity, channel, "删除快照标题二", "删除快照正文二")
	processAllVectors(t, l)
	if err := l.c.RefreshSignIndex(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := ReadSearchVectorSettingsPool(ctx, l.cp)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := l.c.posts.search.currentSignSnapshot(before)
	if snapshot == nil {
		t.Fatal("missing snapshot before delete")
	}
	mustExec(t, l.cp, `UPDATE c_posts.posts SET visibility='DELETED', deleted_at=now() WHERE post_id=$1`, postID)
	after, err := ReadSearchVectorSettingsPool(ctx, l.cp)
	if err != nil {
		t.Fatal(err)
	}
	if after.indexRevision <= before.indexRevision {
		t.Fatalf("post removal did not advance index revision: %d -> %d", before.indexRevision, after.indexRevision)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_embeddings WHERE post_id=$1`, postID); n != 0 {
		t.Fatalf("removed post kept embedding: %d", n)
	}
	if err := l.c.RefreshSignIndex(ctx); err != nil {
		t.Fatal(err)
	}
	refreshed := l.c.posts.search.currentSignSnapshot(after)
	if refreshed == nil {
		t.Fatal("missing refreshed snapshot")
	}
	for _, id := range refreshed.IDs {
		if id == postID {
			t.Fatal("refreshed snapshot retained removed post")
		}
	}
}

func TestHybridDocumentQueryFailureFallsBackToLiteralPostgres(t *testing.T) {
	l := newLab(t)
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	l.c.posts.searchDocuments = true
	mustExec(t, l.cp, `UPDATE c_posts.post_search_document_state SET ready=true,
 normalization_version=pg_collation_actual_version('pg_catalog."und-x-icu"'::regcollation)`)
	owner := sessionTestAccount(t, l, "doc_fail_owner")
	reader := sessionTestAccount(t, l, "doc_fail_reader")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "文档回退").IdentityID
	publishReviewPost(t, l, owner.SessionToken, identity, channel, "文档回退标题", "包含关键词 学")
	mustExec(t, l.cp, `DROP TABLE c_posts.post_search_documents CASCADE`)
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "学", Limit: 20})
	if mode != searchrelevance.ModeTrgmFallback || len(page.Items) != 1 {
		t.Fatalf("hybrid document query failure fallback: mode=%s items=%+v", mode, page.Items)
	}
	lex, lexMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "学", Mode: searchrelevance.RequestModeLexical, Limit: 20})
	if lexMode != searchrelevance.ModeTrgmFallback || len(lex.Items) != 1 {
		t.Fatalf("lexical document query failure fallback: mode=%s items=%+v", lexMode, lex.Items)
	}
}

func TestHybridDeadTaskMetricIsClearedAfterRequeuePostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	owner := sessionTestAccount(t, l, "dead_gauge_owner")
	channel := feedTestChannels(t, l)[0]
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "死任务作者").IdentityID
	publishReviewPost(t, l, owner.SessionToken, identity, channel, "死任务标题", "死任务正文")
	mustExec(t, l.cp, `UPDATE c_posts.post_search_vector_tasks SET state='dead', attempts=2, last_error='test_dead'`)
	l.c.RefreshSearchVectorMetrics(ctx)
	l.c.RefreshSearchVectorMetrics(ctx)
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.TaskDead != 1 {
		t.Fatalf("dead gauge after repeated refresh = %d want 1", snap.TaskDead)
	}
	if _, err := l.c.RequeueDeadSearchVectorTasks(ctx, 10); err != nil {
		t.Fatal(err)
	}
	l.c.RefreshSearchVectorMetrics(ctx)
	snap, alerts := l.c.SearchMetricsSnapshot()
	if snap.TaskDead != 0 {
		t.Fatalf("dead gauge after requeue = %d want 0", snap.TaskDead)
	}
	_ = alerts
}
