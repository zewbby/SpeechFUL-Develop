package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func phase2LabConfig() searchrelevance.Config {
	return searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		UnderstandingEnabled: true, DictionaryEnabled: true,
		RerankEnabled: true, RerankClient: "local", RerankTimeoutMS: 120, RerankTopN: 80, RerankScoreScale: 0.05,
		DiversityEnabled: true, DiversityTemplateCap: 2, DiversityAuthorCap: 2,
		FeedbackEnabled: true,
	}
}

func phase2Publish(t *testing.T, l *lab, bearer [32]byte, identity uuid.UUID, channel, title, body string, tags []string) string {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body, intent.Tags = channel, title, body, tags
	created := postTestCommand(t, l, bearer, postTestKey(t), intent)
	postTestPublish(t, l)
	if created.PostID == "" {
		t.Fatalf("phase2 publish returned empty post id state=%s op=%v code=%s reason=%s title=%s", created.State, created.Operation, created.ErrorCode, created.Reason, intent.Title)
	}
	return created.PostID
}

func indexOfID(items []posts.PublicPostCard, id string) int {
	for i, item := range items {
		if item.PostID == id {
			return i
		}
	}
	return -1
}

func TestPhase2SearchUnderstandingRerankDiversityFeedbackAndAdminPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	enableSearchLab(t, l, phase2LabConfig(), nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_owner")
	reader := sessionTestAccount(t, l, "p2_reader")
	owner2 := sessionTestAccount(t, l, "p2_owner2")
	owner3 := sessionTestAccount(t, l, "p2_owner3")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "阶段二作者").IdentityID
	identity2 := identityChange(t, l.c, owner2.SessionToken, "CREATE", uuid.Nil, "阶段二作者二").IdentityID
	identity3 := identityChange(t, l.c, owner3.SessionToken, "CREATE", uuid.Nil, "阶段二作者三").IdentityID

	lampOpen := phase2Publish(t, l, owner.SessionToken, identity, channels[0], "宿舍护眼台灯九成新",
		"成色九成新，西区3舍，大二下学期，价格50元，在售，编号 HN-2026-0001", []string{"台灯", "宿舍"})
	lampNeg := phase2Publish(t, l, owner.SessionToken, identity, channels[0], "宿舍护眼台灯二手",
		"成色二手，西区3舍，大二下学期，价格50元，在售，编号 HN-2026-0002", []string{"台灯", "宿舍"})
	phase2Publish(t, l, owner.SessionToken, identity, channels[1], "校园自行车全新图书馆",
		"成色全新，图书馆，大一上学期，价格80元，在售，编号 HN-2026-0003", []string{"自行车", "二手"})
	hidden := phase2Publish(t, l, owner.SessionToken, identity, channels[0], "宿舍台灯隐藏帖",
		"九成新台灯 隐藏内容", []string{"台灯"})
	closedLamp := phase2Publish(t, l, owner3.SessionToken, identity3, channels[0], "台灯已售出",
		"九成新台灯 已售出，请勿再联系", []string{"二手"})
	for i := 1; i <= 4; i++ {
		phase2Publish(t, l, owner.SessionToken, identity, channels[2],
			"高数复习资料分享 第"+string(rune('0'+i))+"期",
			"高数复习资料模板内容 第"+string(rune('0'+i))+"期，编号 HN-2026-02"+string(rune('0'+i)),
			[]string{"高数", "复习"})
	}
	core := phase2Publish(t, l, owner2.SessionToken, identity2, channels[0], "高数复习资料核心笔记",
		"高数复习资料核心整理，高等数学重点笔记与真题", []string{"高数", "复习"})
	for i, extra := range []struct{ title, body string }{
		{"高数复习资料重点", "高数复习资料重点笔记整理"},
		{"高数复习资料真题", "高数复习资料真题与答案整理"},
		{"高数复习资料押题", "高数复习资料考前押题与解析"},
	} {
		_ = i
		phase2Publish(t, l, owner2.SessionToken, identity2, channels[3], extra.title, extra.body, []string{"高数", "复习"})
	}
	// Hidden post must leave the alias projection and search results.
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, hidden)
	processAllVectors(t, l)
	// Alias/pinyin fields are populated by the triggers.
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_documents WHERE post_id=$1 AND title_pinyin<>''`, lampOpen); n != 1 {
		t.Fatal("alias document trigger did not populate pinyin fields")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_documents WHERE post_id=$1`, hidden); n != 0 {
		t.Fatal("hidden post retained alias document")
	}

	// Negation + structured constraints: rerank/negation must rank the
	// non-second-hand lamp above the decoy and exclude the hidden post.
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "求购九成新台灯，不要二手，预算120元以内", Limit: 10, IncludeSuggestion: true,
	})
	if mode != searchrelevance.ModeHybrid || len(page.Items) == 0 {
		t.Fatalf("phase2 negation search: mode=%s items=%+v", mode, page.Items)
	}
	openIdx, negIdx := indexOfID(page.Items, lampOpen), indexOfID(page.Items, lampNeg)
	if openIdx < 0 || (negIdx >= 0 && negIdx < openIdx) {
		t.Fatalf("negation decoy outranked target: open=%d neg=%d items=%+v", openIdx, negIdx, page.Items)
	}
	if indexOfID(page.Items, hidden) >= 0 {
		t.Fatal("hidden post returned by phase2 search")
	}
	// Closed-status candidate is downweighted (not deleted) for a normal query
	// and ranked below the open target for an explicit negation.
	openLampPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 20})
	openIdx, closedIdx := indexOfID(openLampPage.Items, lampOpen), indexOfID(openLampPage.Items, closedLamp)
	if openIdx < 0 || closedIdx < 0 || closedIdx < openIdx {
		t.Fatalf("closed status ordering: open=%d closed=%d items=%+v", openIdx, closedIdx, openLampPage.Items)
	}
	negLampPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯 不要已售", Limit: 20})
	negOpen, negClosed := indexOfID(negLampPage.Items, lampOpen), indexOfID(negLampPage.Items, closedLamp)
	if negOpen < 0 || (negClosed >= 0 && negClosed < negOpen) {
		t.Fatalf("negated status ordering: open=%d closed=%d items=%+v", negOpen, negClosed, negLampPage.Items)
	}

	// Identifier query keeps exact priority and semantic off.
	identPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "HN-2026-0001", Limit: 10})
	if len(identPage.Items) == 0 || identPage.Items[0].PostID != lampOpen {
		t.Fatalf("identifier exact priority failed: %+v", identPage.Items)
	}

	// Typo query returns the candidate via bounded expansion + suggestion, and
	// does not silently rewrite the authoritative query keyword.
	typoPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if len(typoPage.Items) == 0 || indexOfID(typoPage.Items, lampOpen) < 0 {
		t.Fatalf("typo expansion recall failed: %+v", typoPage.Items)
	}
	if !strings.Contains(typoPage.Suggestion, "台灯") {
		t.Fatalf("missing typo suggestion: %q", typoPage.Suggestion)
	}
	legacyPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10})
	if legacyPage.Suggestion != "" {
		t.Fatalf("suggestion leaked without opt-in header: %q", legacyPage.Suggestion)
	}
	// Pinyin query via dictionary + pinyin index.
	pyPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "sushe taideng", Limit: 10})
	if len(pyPage.Items) == 0 || indexOfID(pyPage.Items, lampOpen) < 0 {
		t.Fatalf("pinyin recall failed: %+v", pyPage.Items)
	}

	// Diversity caps template/author concentration and keeps the core result.
	divPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "高数复习资料", Limit: 20})
	if indexOfID(divPage.Items, core) < 0 {
		t.Fatalf("core diversity result missing: %+v", divPage.Items)
	}
	templateCount := 0
	for _, item := range divPage.Items {
		if strings.Contains(item.Title, "高数复习资料分享") {
			templateCount++
		}
	}
	if templateCount > 2 {
		t.Fatalf("template cap exceeded: %d", templateCount)
	}

	// sort=latest bypasses phase-two rerank/understanding and stays lexical.
	latestPage, latestMode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Sort: posts.SearchLatest, Limit: 10, IncludeSuggestion: true})
	if latestMode != searchrelevance.ModeLexicalOnly || len(latestPage.Items) < 2 || latestPage.Suggestion != "" {
		t.Fatalf("sort=latest changed: mode=%s suggestion=%q items=%d", latestMode, latestPage.Suggestion, len(latestPage.Items))
	}
	for i := 1; i < len(latestPage.Items); i++ {
		if latestPage.Items[i].PublishedAt.After(latestPage.Items[i-1].PublishedAt) {
			t.Fatal("sort=latest order changed")
		}
	}

	// Feedback events are anonymized: query hash only, click and re-search
	// recorded, dashboard aggregate available.
	queryHash := func(kw string) string {
		sum := sha256.Sum256([]byte(searchrelevance.NormalizeQuery(kw)))
		return hex.EncodeToString(sum[:])
	}
	if n := waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE event_type='search' AND query_sha256=$1`, 2, queryHash("台登")); n < 2 {
		t.Fatalf("search feedback events missing: %d", n)
	}
	if n := waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE event_type='search' AND re_search=true`, 1); n < 1 {
		t.Fatal("re-search feedback not recorded")
	}
	pos := 0
	ack, err := l.c.RecordSearchFeedback(ctx, reader.SessionToken, SearchFeedbackInput{Event: "click", Keyword: "台登", PostID: lampOpen, Position: &pos})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := ack.Value.(posts.SearchFeedbackAck); !ok || !a.Recorded {
		t.Fatalf("feedback ack: %+v", ack.Value)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE event_type='click' AND query_sha256=$1 AND post_id=$2`, queryHash("台登"), lampOpen); n != 1 {
		t.Fatal("click feedback not stored anonymously")
	}

	// Admin dictionary maintenance: list, upsert, publish, audit, runtime reload.
	admin := moderationActor(t, l, "p2_admin_actor", "ADMIN")
	plain := moderationActor(t, l, "p2_plain_actor", "")
	if _, err = l.c.ManageSearchDictionary(ctx, plain.SessionToken, SearchDictionaryInput{Action: "list"}); err == nil {
		t.Fatal("non-admin dictionary access accepted")
	}
	listResp, err := l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{Action: "list"})
	if err != nil {
		t.Fatal(err)
	}
	listMap, ok := listResp.Value.(map[string]any)
	if !ok {
		t.Fatalf("dictionary list response: %+v", listResp.Value)
	}
	if _, ok := listMap["dictionaryVersion"]; !ok {
		t.Fatalf("dictionary list response: %+v", listResp.Value)
	}
	// Transient zero-result/re-search mining candidates are visible to ADMIN
	// only and still require manual dictionary upsert/publish confirmation.
	candResp, err := l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{Action: "candidates"})
	if err != nil {
		t.Fatal(err)
	}
	candMap, _ := candResp.Value.(map[string]any)
	foundMined := false
	if items, ok := candMap["candidates"].([]map[string]any); ok {
		for _, item := range items {
			if item["term"] == "台登" {
				foundMined = true
			}
		}
	}
	if !foundMined {
		t.Fatalf("mined candidate missing from admin review list: %+v", candResp.Value)
	}
	enabled := true
	if _, err = l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{
		Action: "upsert", EntryID: "custom_p2", Standard: "专属测试词", Aliases: []string{"专属别名"},
		Enabled: &enabled, Description: "phase2 custom term",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{
		Action: "upsert", EntryID: "custom_math_p2", Standard: "专属高数", Aliases: []string{"专属微积分", "专属数学"},
		Enabled: &enabled, Description: "bidirectional alias term",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{Action: "publish", Description: "publish snapshot"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_dictionary_versions`); n < 2 {
		t.Fatalf("dictionary version records missing: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1 AND action IN ('dictionary_upsert','dictionary_publish')`, admin.AccountID); n < 3 {
		t.Fatalf("dictionary audit rows missing: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_document_state WHERE singleton AND NOT ready`); n != 1 {
		t.Fatalf("dictionary publish did not reset alias projection readiness: %d", n)
	}
	customPost := phase2Publish(t, l, owner.SessionToken, identity, channels[1], "专属测试词商品", "专属测试词 详情内容", []string{"测试"})
	processAllVectors(t, l)
	if err := l.c.RefreshSearchAliasDocuments(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_alias_document_state WHERE singleton AND ready`); n != 1 {
		t.Fatalf("alias projection did not become ready after backfill: %d", n)
	}
	customPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "专属别名", Limit: 10})
	if indexOfID(customPage.Items, customPost) < 0 {
		t.Fatalf("custom dictionary alias expansion did not recall post: %+v", customPage.Items)
	}
	// Bidirectional alias recall: document contains one alias; query standard
	// or a sibling alias must still recall it through alias_text.
	customAliasPost := phase2Publish(t, l, owner.SessionToken, identity, channels[1], "专属微积分笔记", "专属微积分 复习资料", []string{"学习"})
	processAllVectors(t, l)
	if err := l.c.RefreshSearchAliasDocuments(ctx, 20); err != nil {
		t.Fatal(err)
	}
	for _, kw := range []string{"专属高数", "专属数学"} {
		aliasPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: kw, Limit: 20})
		if indexOfID(aliasPage.Items, customAliasPost) < 0 {
			t.Fatalf("bidirectional alias recall %q failed: %+v", kw, aliasPage.Items)
		}
	}

	// A/B experiment assignment and rollback via audited admin action.
	if _, err = l.c.SetSearchExperimentAudited(ctx, plain.SessionToken, true, 0, nil, "p2-exp"); err == nil {
		t.Fatal("non-admin experiment update accepted")
	}
	if _, err = l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, true, 0, nil, "p2-exp"); err != nil {
		t.Fatal(err)
	}
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10})
	if _, err = l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, true, 100, nil, "p2-exp"); err != nil {
		t.Fatal(err)
	}
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.ExperimentCounts["control"] < 1 || snap.ExperimentCounts["treatment"] < 1 {
		t.Fatalf("experiment metrics missing: %+v", snap.ExperimentCounts)
	}
	if _, err = l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, false, 0, nil, "p2-exp"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE actor_account_id=$1 AND action='set_experiment'`, admin.AccountID); n != 3 {
		t.Fatalf("experiment audit rows: %d", n)
	}

	if n := waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE event_type='search'`, 1); n < 1 {
		t.Fatal("search feedback writer did not persist events")
	}
	metricsResp, err := l.c.ReadSearchAdminMetrics(ctx, admin.SessionToken)
	if err != nil {
		t.Fatal(err)
	}
	adminMetrics, ok := metricsResp.Value.(SearchAdminMetrics)
	if !ok {
		t.Fatalf("admin metrics type: %T", metricsResp.Value)
	}
	if adminMetrics.Feedback.Searches == 0 || adminMetrics.Feedback.Clicks != 1 || adminMetrics.Metrics.RerankTotal == 0 || adminMetrics.Guardrails == nil {
		t.Fatalf("admin metrics incomplete: %+v", adminMetrics)
	}
}

func TestPhase2RerankTimeoutCircuitFallbackAndFreshnessPostgres(t *testing.T) {
	var slowCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowCalls.Add(1)
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer server.Close()
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		UnderstandingEnabled: true, DictionaryEnabled: true,
		RerankEnabled: true, RerankClient: "http", RerankEndpoint: server.URL, RerankModel: "test-rerank",
		RerankTimeoutMS: 40, RerankTopN: 20, RerankScoreScale: 0.05,
		BreakerFailureThreshold: 2, BreakerMinSamples: 2, BreakerOpenSeconds: 60,
		DiversityEnabled: true, DiversityTemplateCap: 2, DiversityAuthorCap: 2,
		FreshnessEnabled: true, FreshnessHalfLifeHrs: 24,
	}
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_timeout_owner")
	reader := sessionTestAccount(t, l, "p2_timeout_reader")
	channels := feedTestChannels(t, l)
	// Configure per-channel freshness after reading channel IDs: the feed test
	// channels use catalog order; make all channels decay with a 1-hour half-life
	// by leaving the default half-life 24h is too slow, so use a custom map with
	// a channel not used? Instead test fallback latency and observability here;
	// freshness ordering is covered deterministically in searchrelevance tests.
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "超时作者").IdentityID
	publish := func(title, body string, tags []string) string {
		intent := postTestIntent(t, l, identity)
		intent.ChannelID, intent.Title, intent.Body, intent.Tags = channels[0], title, body, tags
		created := postTestCommand(t, l, owner.SessionToken, postTestKey(t), intent)
		postTestPublish(t, l)
		return created.PostID
	}
	p1 := publish("超时回退台灯", "九成新台灯，价格40元", []string{"台灯"})
	publish("超时回退自行车", "校园自行车转让", []string{"自行车"})
	processAllVectors(t, l)
	start := time.Now()
	page, mode := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 10})
	elapsed := time.Since(start)
	if mode != searchrelevance.ModeHybrid || len(page.Items) == 0 || page.Items[0].PostID != p1 {
		t.Fatalf("timeout fallback lost literal results: mode=%s items=%+v", mode, page.Items)
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("rerank hard timeout not bounded: %v", elapsed)
	}
	// Admin debug surfaces rerank timeout observably without raw query text.
	admin := moderationActor(t, l, "p2_timeout_admin", "ADMIN")
	debugResp, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 10}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	debug, ok := debugResp.Value.(*HybridSearchDebug)
	if !ok || debug.RerankStatus != searchrelevance.RerankStatusTimeout {
		t.Fatalf("rerank timeout not observable: %#v", debugResp.Value)
	}
	if debug.RerankUsed {
		t.Fatal("timed out rerank marked used")
	}
	// Repeated failures open the circuit so later searches do not wait.
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "自行车", Limit: 10})
	before := slowCalls.Load()
	start = time.Now()
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 10})
	elapsed = time.Since(start)
	if slowCalls.Load() != before {
		t.Fatalf("open circuit still called reranker: %d -> %d", before, slowCalls.Load())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("open circuit fallback too slow: %v", elapsed)
	}
	snap, _ := l.c.SearchMetricsSnapshot()
	if snap.RerankByStatus[searchrelevance.RerankStatusTimeout] == 0 || snap.RerankByStatus[searchrelevance.RerankStatusCircuit] == 0 {
		t.Fatalf("rerank fallback metrics missing: %+v", snap.RerankByStatus)
	}
}
