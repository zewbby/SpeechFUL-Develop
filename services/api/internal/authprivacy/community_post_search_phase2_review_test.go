package authprivacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func waitForCount(t *testing.T, pool *pgxpool.Pool, query string, want int, args ...any) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	last := 0
	for time.Now().Before(deadline) {
		if err := pool.QueryRow(context.Background(), query, args...).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if last >= want {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	return last
}

func TestPhase2ReviewBackfillPinyinParityAndRetentionPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_review_owner")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "复核作者").IdentityID

	// SQL and Go pinyin projection parity (ASCII, digits, unknown Han fallback,
	// traditional characters, emoji/punctuation).
	for _, text := range []string{"C语言", "b站", "Python3", "龘", "宿舍台灯", "a😀b", "圖書館", "  英语  "} {
		var full, initials string
		if err := l.cp.QueryRow(ctx, `SELECT c_posts.post_search_pinyin($1,false), c_posts.post_search_pinyin($1,true)`, text).Scan(&full, &initials); err != nil {
			t.Fatal(err)
		}
		if full != searchrelevance.PinyinFull(text) || initials != searchrelevance.PinyinInitials(text) {
			t.Fatalf("pinyin parity mismatch for %q: sql=%q/%q go=%q/%q", text, full, initials, searchrelevance.PinyinFull(text), searchrelevance.PinyinInitials(text))
		}
	}

	postsPublished := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		postsPublished = append(postsPublished, phase2Publish(t, l, owner.SessionToken, identity, channels[0],
			"回填测试"+string(rune('A'+i)), "快递 校园网 测试内容", []string{"测试"}))
	}
	if err := l.c.RefreshSearchAliasDocuments(ctx, 20); err != nil {
		t.Fatal(err)
	}
	// Backfill lock conflict must return -1, keep cursor and remain not ready.
	mustExec(t, l.cp, `UPDATE c_posts.post_search_alias_document_state SET ready=false, last_post_id='00000000-0000-0000-0000-000000000000' WHERE singleton`)
	tx, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var locked string
	if err := tx.QueryRow(ctx, `SELECT post_id FROM c_posts.posts ORDER BY post_id LIMIT 1 FOR NO KEY UPDATE`).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	var processed int
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.backfill_post_search_alias_documents(10)`).Scan(&processed); err != nil {
		t.Fatal(err)
	}
	if processed != -1 {
		t.Fatalf("locked backfill returned %d want -1", processed)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_document_state WHERE singleton AND NOT ready AND last_post_id='00000000-0000-0000-0000-000000000000'`); n != 1 {
		t.Fatal("locked backfill advanced cursor or mistakenly marked ready")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// A partial batch must not mark ready until the tail is verified.
	mustExec(t, l.cp, `UPDATE c_posts.post_search_alias_document_state SET ready=false, last_post_id='00000000-0000-0000-0000-000000000000' WHERE singleton`)
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.backfill_post_search_alias_documents(1)`).Scan(&processed); err != nil || processed != 1 {
		t.Fatalf("first partial batch=%d err=%v", processed, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_document_state WHERE singleton AND NOT ready`); n != 1 {
		t.Fatal("partial batch marked projection ready")
	}
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.backfill_post_search_alias_documents(10)`).Scan(&processed); err != nil {
		t.Fatal(err)
	}
	if processed != 2 {
		t.Fatalf("remaining batch=%d want 2", processed)
	}
	// Reaching the end in a shorter-than-batch scan marks ready immediately.
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_document_state WHERE singleton AND ready`); n != 1 {
		t.Fatal("projection ready not set after reaching tail")
	}
	// Feedback retention cleanup.
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_feedback_events(event_type,query_sha256,created_at) VALUES('search',$1,now()-interval '45 days')`, strings.Repeat("a", 64))
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_feedback_events(event_type,query_sha256,created_at) VALUES('search',$1,now())`, strings.Repeat("b", 64))
	if _, err := l.c.PruneSearchFeedback(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE query_sha256=$1`, strings.Repeat("a", 64)); n != 0 {
		t.Fatal("expired feedback event not pruned")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE query_sha256=$1`, strings.Repeat("b", 64)); n != 1 {
		t.Fatal("recent feedback event unexpectedly pruned")
	}
}

func TestPhase2ReviewCursorRerankTimeoutCircuitAndFreshnessBucketPostgres(t *testing.T) {
	var slow atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		var request struct {
			Documents []struct {
				ID string `json:"id"`
			} `json:"documents"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		results := make([]map[string]any, 0, len(request.Documents))
		for i, doc := range request.Documents {
			results = append(results, map[string]any{
				"id":              doc.ID,
				"index":           i,
				"relevance_score": float64(i+1) / float64(len(request.Documents)+1),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	defer server.Close()
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		UnderstandingEnabled: true, DictionaryEnabled: true,
		RerankEnabled: true, RerankClient: "http", RerankEndpoint: server.URL, RerankModel: "review-rerank",
		RerankTimeoutMS: 40, RerankTopN: 8, RerankScoreScale: 0.05, RerankCacheTTLSeconds: 1,
		BreakerFailureThreshold: 1, BreakerMinSamples: 1, BreakerOpenSeconds: 60,
		DiversityEnabled: true, DiversityTemplateCap: 2, DiversityAuthorCap: 2,
		FreshnessEnabled: true, FreshnessHalfLifeHrs: 24, FreshnessBucketSecs: 3600,
	}
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_review_cursor_owner")
	reader := sessionTestAccount(t, l, "p2_review_cursor_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "游标作者").IdentityID
	for i := 0; i < 6; i++ {
		phase2Publish(t, l, owner.SessionToken, identity, channels[i%len(channels)],
			"台灯游标"+string(rune('A'+i)), "台灯测试", []string{"台灯"})
	}
	processAllVectors(t, l)
	page1, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 2})
	if page1.NextCursor == nil {
		t.Fatal("missing first page cursor")
	}
	cursor := *page1.NextCursor
	// Cache hit continuation succeeds immediately.
	page2, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 2, Cursor: cursor})
	if len(page2.Items) == 0 {
		t.Fatal("cache-hit continuation returned no items")
	}
	// Cache expiry with identical upstream result keeps the session valid.
	time.Sleep(1100 * time.Millisecond)
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 2, Cursor: cursor}); err != nil {
		t.Fatalf("same-result post-expiry continuation rejected: %v", err)
	}
	// Cache expiry + rerank timeout changes ordering basis: must yield CURSOR_INVALID.
	time.Sleep(1100 * time.Millisecond)
	slow.Store(true)
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 2, Cursor: cursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("timeout continuation got %v want CURSOR_INVALID", err)
	}
	// Circuit follows the failed probe and must also invalidate rather than switch ordering.
	slow.Store(false)
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 4, Cursor: cursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("circuit continuation got %v want CURSOR_INVALID", err)
	}
}

func TestPhase2ReviewFreshnessBucketCursorInvalidPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	cfg.FreshnessEnabled = true
	cfg.FreshnessHalfLifeHrs = 24
	cfg.FreshnessBucketSecs = 2
	cfg.RerankEnabled = false
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_review_fresh_owner")
	reader := sessionTestAccount(t, l, "p2_review_fresh_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "时效作者").IdentityID
	for i := 0; i < 4; i++ {
		phase2Publish(t, l, owner.SessionToken, identity, channels[0],
			"时效台灯"+string(rune('A'+i)), "台灯 时效测试", []string{"台灯"})
	}
	processAllVectors(t, l)
	// Align just after a 2-second bucket boundary so page 1 stays inside one bucket.
	now := time.Now()
	wait := now.Truncate(2 * time.Second).Add(2*time.Second + 150*time.Millisecond).Sub(now)
	time.Sleep(wait)
	page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 1})
	if page.NextCursor == nil {
		t.Fatal("missing freshness page cursor")
	}
	time.Sleep(2100 * time.Millisecond)
	if _, err := l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 1, Cursor: *page.NextCursor}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("cross-bucket cursor got %v want CURSOR_INVALID", err)
	}
}

func TestPhase2ReviewDiversityBeyondTopNAsyncFeedbackAndLockPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	cfg.RerankTopN = 8
	cfg.RerankScoreScale = 0.05
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	reader := sessionTestAccount(t, l, "p2_review_div_reader")
	channels := feedTestChannels(t, l)
	publishSeq := 0
	publishBy := func(name, channel, title, body string, tags []string) string {
		publishSeq++
		account := sessionTestAccount(t, l, name)
		nickname := fmt.Sprintf("测试作者%d", publishSeq)
		identity := identityChange(t, l.c, account.SessionToken, "CREATE", uuid.Nil, nickname).IdentityID
		return phase2Publish(t, l, account.SessionToken, identity, channel, title, body, tags)
	}
	templateSuffix := []string{"甲", "乙", "丙", "丁", "戊", "己", "庚", "辛", "壬", "癸"}
	core := publishBy("p2_div_core", channels[0], "高数复习资料核心笔记", "高数复习资料核心整理", []string{"高数", "复习"})
	for i := 0; i < 10; i++ {
		publishBy(fmt.Sprintf("p2_div_tpl_%d", i), channels[0],
			fmt.Sprintf("高数复习资料分享 第%d期", i+1), "高数复习资料模板内容", []string{"高数", "复习"})
	}
	closed := publishBy("p2_div_closed", channels[1], "高数复习资料状态", "高数复习资料 已售出", []string{"复习"})
	for i := 0; i < 8; i++ {
		publishBy(fmt.Sprintf("p2_div_open_%d", i), channels[1],
			"高数复习资料"+templateSuffix[i], "高数复习资料内容", []string{"高数", "复习"})
	}
	processAllVectors(t, l)
	page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "高数复习资料", Limit: 20})
	if indexOfID(page.Items, core) < 0 {
		t.Fatalf("core candidate missing under topN-outside diversity: %+v", page.Items)
	}
	templateCount, closedIdx := 0, -1
	for i, item := range page.Items {
		if strings.HasPrefix(item.Title, "高数复习资料分享") {
			templateCount++
		}
		if item.PostID == closed {
			closedIdx = i
		}
	}
	if templateCount > 2 {
		t.Fatalf("template cap bypassed beyond rerank topN: %d", templateCount)
	}
	if closedIdx < 0 || closedIdx < 8 {
		t.Fatalf("closed candidate beyond topN was not downweighted/observable: idx=%d", closedIdx)
	}
	// Closed-status adjustment must be observable even for a candidate beyond topN.
	admin := moderationActor(t, l, "p2_review_div_admin", "ADMIN")
	debugResp, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: "高数复习资料", Limit: 20}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	debug, ok := debugResp.Value.(*HybridSearchDebug)
	if !ok {
		t.Fatalf("debug type: %T", debugResp.Value)
	}
	foundClosedAdjustment := false
	for _, c := range debug.FusedCandidates {
		if c.PostID == closed && strings.Contains(strings.Join(c.Adjustments, ","), "closed_status") {
			foundClosedAdjustment = true
		}
	}
	if !foundClosedAdjustment {
		t.Fatal("closed_status adjustment missing for topN-outside candidate")
	}

	// Async feedback writer: holding an ACCESS EXCLUSIVE lock on the feedback
	// table must not block the search response.
	tx, err := l.cp.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE c_posts.post_search_feedback_events IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "高数复习资料", Limit: 5})
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("search blocked on feedback table lock: %v", elapsed)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE event_type='search'`, 1); n < 1 {
		t.Fatal("async feedback event was not written after lock release")
	}
}

func TestPhase2ReviewRuntimeAliasBackfillAndResetPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	// The isolated fixture applies raw migrations only; apply the checked-in
	// grant script before probing the restricted runtime role, matching the
	// deployment order (migrations, then grant-community.sql).
	if _, err := l.cp.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.goose_db_version(version_id bigint,is_applied boolean)`); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("../../../../infra/postgres/grant-community.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, string(source))
	dsn := os.Getenv("AUTHLAB_POSTS_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("restricted runtime DSN absent")
	}
	runtime, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	var role string
	if err := runtime.QueryRow(ctx, `SELECT current_user`).Scan(&role); err != nil || role != "hnuhole_c_runtime" {
		t.Fatalf("expected restricted runtime fixture, got %q: %v", role, err)
	}
	if _, err := runtime.Exec(ctx, `SELECT c_posts.reset_post_search_alias_document_state()`); err != nil {
		t.Fatalf("runtime reset alias document state failed: %v", err)
	}
	var processed int
	if err := runtime.QueryRow(ctx, `SELECT c_posts.backfill_post_search_alias_documents(10)`).Scan(&processed); err != nil {
		t.Fatalf("runtime alias backfill failed: %v", err)
	}
	var ready bool
	if err := l.cp.QueryRow(ctx, `SELECT ready FROM c_posts.post_search_alias_document_state WHERE singleton`).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	_ = ready
	_ = processed
}
