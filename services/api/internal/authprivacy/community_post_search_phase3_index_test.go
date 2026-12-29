package authprivacy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func manageIndex(t *testing.T, l *lab, token [32]byte, in SearchIndexInput) any {
	t.Helper()
	response, err := l.c.ManageSearchIndex(context.Background(), token, in)
	if err != nil {
		t.Fatal(err)
	}
	return response.Value
}

func TestPhase3IndexVersioningShadowSwitchRollbackExportImportPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		IndexVersioningEnabled: true, ShadowEvalAssetsDir: "../../testdata/search-eval-phase2",
	}
	phase3EnableSearch(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p3i_owner")
	reader := sessionTestAccount(t, l, "p3i_reader")
	admin := moderationActor(t, l, "p3i_admin", "ADMIN")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "索引作者").IdentityID
	p1 := phase3PublishPost(t, l, owner.SessionToken, identity, channels[0], "量子力学教材", "物理课程教材 上册", []string{"教材"})
	p2 := phase3PublishPost(t, l, owner.SessionToken, identity, channels[0], "线性代数笔记", "数学课程教材 手写", []string{"教材"})
	p3 := phase3PublishPost(t, l, owner.SessionToken, identity, channels[1], "思政教材", "公共课教材", []string{"教材"})
	processAllVectors(t, l)
	_ = p2
	_ = p3
	totalDocs := 3

	status0 := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "status"}).(map[string]any)
	if status0["activeVersion"] != "v1" {
		t.Fatalf("initial active version wrong: %+v", status0)
	}
	// v1 registry metadata must follow the runtime legacy vector settings
	// (mock-model/16), not the migration seed (BAAI/bge-m3/1024), and coverage/
	// export must use the canonical v1 settings.
	v1Entry := map[string]any(nil)
	for _, raw := range status0["versions"].([]map[string]any) {
		if raw["version"] == "v1" {
			v1Entry = raw
		}
	}
	if v1Entry == nil || v1Entry["embeddingModel"] != "mock-model" || v1Entry["dimension"] != 16 || v1Entry["coverage"].(int64) != int64(totalDocs) || v1Entry["visiblePosts"].(int64) != int64(totalDocs) {
		t.Fatalf("v1 canonical status wrong: %+v", v1Entry)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_index_versions WHERE version='v1' AND embedding_model='mock-model' AND dimension=16`); n != 1 {
		t.Fatal("v1 registry metadata did not sync with vector settings")
	}
	v1Export := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "export", Version: "v1", Limit: 100}).(map[string]any)
	if v1Export["embeddingModel"] != "mock-model" || v1Export["dimension"] != 16 {
		t.Fatalf("v1 export metadata wrong: %+v", v1Export)
	}
	v1Items := v1Export["items"].([]map[string]any)
	if len(v1Items) != totalDocs {
		t.Fatalf("v1 export item count=%d", len(v1Items))
	}
	for _, item := range v1Items {
		if item["embeddingModel"] != "mock-model" || item["dimension"] != 16 {
			t.Fatalf("v1 export item metadata mismatch: %+v", item)
		}
	}
	// Register a shadow version with a different model and dimension.
	manageIndex(t, l, admin.SessionToken, SearchIndexInput{
		Action: "register", Version: "v2", EmbeddingModel: "shadow-model-v2", Dimension: 32,
		FormatVersion: "v1", MaxCodePoints: 2000, Description: "phase3 shadow index",
	})
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_index_versions WHERE version='v2' AND state='shadow'`); n != 1 {
		t.Fatal("shadow version not registered")
	}
	bf := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "backfill", Version: "v2", BatchSize: 50}).(map[string]any)
	if bf["processed"].(int) < totalDocs || bf["ready"] != true {
		t.Fatalf("shadow backfill did not process visible posts: %+v", bf)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_versioned_vector_tasks WHERE index_version='v2' AND state='pending'`); n != totalDocs {
		t.Fatalf("shadow tasks pending=%d", n)
	}
	if processed := l.c.ProcessVersionedSearchVectorTasks(ctx, "v2-worker", 100); processed != totalDocs {
		t.Fatalf("versioned worker processed=%d", processed)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_versioned_embeddings WHERE index_version='v2' AND embedding_model='shadow-model-v2' AND dimension=32`); n != totalDocs {
		t.Fatalf("shadow embeddings written=%d", n)
	}
	// Idempotent re-backfill/worker does not duplicate or corrupt rows.
	if processed := l.c.ProcessVersionedSearchVectorTasks(ctx, "v2-worker", 100); processed != 0 {
		t.Fatalf("idempotent worker processed=%d", processed)
	}

	// Shadow evaluation report covers phase-two metrics and gates switch.
	eval := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "evaluate", Version: "v2"}).(map[string]any)
	if eval["passed"] != true || len(eval["reportSha256"].(string)) != 64 {
		t.Fatalf("shadow evaluation failed: %+v", eval)
	}
	var reportMap map[string]any
	if err := json.Unmarshal(eval["report"].(json.RawMessage), &reportMap); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"baseline", "phase1", "phase2", "phase2Overall", "acceptance", "params"} {
		if _, ok := reportMap[field]; !ok {
			t.Fatalf("evaluation report missing phase2 field %s", field)
		}
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_index_evaluations WHERE index_version='v2' AND passed`); n != 1 {
		t.Fatal("evaluation not recorded")
	}

	// Export v2 embeddings before switching (all rows).
	exported := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "export", Version: "v2", Limit: 100}).(map[string]any)
	exportItems := exported["items"].([]map[string]any)
	if len(exportItems) != totalDocs {
		t.Fatalf("export item count=%d", len(exportItems))
	}

	// Cursor issued on active v1 must be invalid after switch.
	legacyFirst, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 1})
	if legacyFirst.NextCursor == nil || len(legacyFirst.Items) != 1 {
		t.Fatalf("expected v1 cursor: %+v", legacyFirst)
	}
	switchResp := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "switch", Version: "v2", Reason: "shadow passed"})
	if switchResp.(map[string]any)["activeVersion"] != "v2" {
		t.Fatalf("switch failed: %+v", switchResp)
	}
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 1, Cursor: *legacyFirst.NextCursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("old index cursor not invalidated after switch: %v", err)
	}
	activePage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "量子力学", Limit: 10})
	if indexOfID(activePage.Items, p1) < 0 {
		t.Fatalf("v2 active hybrid search missing literal result: %+v", activePage.Items)
	}
	// Prove queries use only the active version: removing all v2 embeddings
	// leaves zero semantic candidates even though legacy v1 still has all posts.
	mustExec(t, l.cp, `DELETE FROM c_posts.post_search_versioned_embeddings WHERE index_version='v2'`)
	mustExec(t, l.cp, `DELETE FROM c_posts.post_search_versioned_embedding_state WHERE index_version='v2'`)
	debugResp, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 10, Sort: posts.SearchRelevance}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	debug, ok := debugResp.Value.(*HybridSearchDebug)
	if !ok || debug.SemCount != 0 {
		t.Fatalf("active v2 semantic count wrong (mixed version?): %+v", debugResp.Value)
	}

	// Rollback to legacy v1; old v2 cursor invalid; legacy semantic count restored.
	v2Page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 1})
	if v2Page.NextCursor == nil {
		t.Fatalf("missing v2 cursor")
	}
	rollback := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "rollback", Version: "v1", Reason: "rollback drill"})
	if rollback.(map[string]any)["activeVersion"] != "v1" {
		t.Fatalf("rollback failed: %+v", rollback)
	}
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 1, Cursor: *v2Page.NextCursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("old v2 cursor not invalidated after rollback: %v", err)
	}
	debugRollback, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: "教材", Limit: 10, Sort: posts.SearchRelevance}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	dbgRollback := debugRollback.Value.(*HybridSearchDebug)
	if dbgRollback.SemCount <= 0 || dbgRollback.SemCount > totalDocs {
		t.Fatalf("rollback semantic count=%d", dbgRollback.SemCount)
	}

	// Cleanup retires inactive v2 and deletes its versioned data.
	manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "cleanup", Version: "v2"})
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_versioned_embeddings WHERE index_version='v2'`); n != 0 {
		t.Fatalf("retired v2 embeddings retained: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_index_versions WHERE version='v2' AND state='retired'`); n != 1 {
		t.Fatal("v2 not retired")
	}

	// Register v3, import the previously exported v2 embeddings, verify coverage.
	manageIndex(t, l, admin.SessionToken, SearchIndexInput{
		Action: "register", Version: "v3", EmbeddingModel: "shadow-model-v2", Dimension: 32,
		FormatVersion: "v1", MaxCodePoints: 2000, Description: "import target",
	})
	importItems := make([]SearchIndexImportItem, 0, len(exportItems))
	for _, item := range exportItems {
		importItems = append(importItems, SearchIndexImportItem{
			PostID: item["postId"].(string), ContentHash: item["contentHash"].(string),
			EmbeddingModel: item["embeddingModel"].(string), Dimension: item["dimension"].(int),
			FormatVersion: item["formatVersion"].(string), Embedding: item["embedding"].(string),
			EmbeddingI8: item["embeddingI8"].(string), EmbeddingI16: item["embeddingI16"].(string), SignBits: item["signBits"].(string),
		})
	}
	imported := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "import", Version: "v3", Items: importItems}).(map[string]any)
	if imported["imported"].(int) != totalDocs || imported["skipped"].(int) != 0 {
		t.Fatalf("import result wrong: %+v", imported)
	}
	status3 := manageIndex(t, l, admin.SessionToken, SearchIndexInput{Action: "status"}).(map[string]any)
	foundV3 := false
	for _, raw := range status3["versions"].([]map[string]any) {
		if raw["version"] == "v3" {
			foundV3 = true
			if raw["coverage"].(int64) != int64(totalDocs) || raw["visiblePosts"].(int64) != int64(totalDocs) {
				t.Fatalf("v3 coverage wrong: %+v", raw)
			}
		}
	}
	if !foundV3 {
		t.Fatalf("v3 missing from status: %+v", status3)
	}
	// Switching to an unevaluated version is rejected.
	_, err = l.c.ManageSearchIndex(ctx, admin.SessionToken, SearchIndexInput{Action: "switch", Version: "v3"})
	var pe *PostError
	if !errors.As(err, &pe) || pe.Code != "SEARCH_INDEX_NOT_EVALUATED" {
		t.Fatalf("unevaluated switch error: %v", err)
	}
	// Audit trail includes index actions without raw query content.
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE action IN ('index_status','index_register','index_backfill','index_shadow_eval','index_switch','index_rollback','index_cleanup','index_export','index_import')`); n < 9 {
		t.Fatalf("index audit rows=%d", n)
	}
	_ = strings.TrimSpace
}
