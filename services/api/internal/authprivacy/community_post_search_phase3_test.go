package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type phase3FakeValidator struct{}

func (phase3FakeValidator) Inspect(_ context.Context, data []byte) (postmedia.Metadata, error) {
	sum := sha256.Sum256(data)
	return postmedia.Metadata{
		MIME: "image/png", Width: 1, Height: 1, DisplayWidth: 1, DisplayHeight: 1,
		Frames: 1, SHA256: hex.EncodeToString(sum[:]), ByteLength: len(data),
	}, nil
}

type phase3FakeOCR struct {
	text  string
	err   error
	calls int
}

func (f *phase3FakeOCR) Recognize(_ context.Context, _ []byte) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.calls++
	return f.text, nil
}
func (f *phase3FakeOCR) Name() string     { return "fake-ocr-v1" }
func (f *phase3FakeOCR) Language() string { return "chi_sim+eng" }

func phase3EnableSearch(t *testing.T, l *lab, cfg searchrelevance.Config, ocr postmedia.OCRClient) {
	t.Helper()
	config := PostConfig{Environment: "text-post-lab", SearchEnvironment: "test", Search: &cfg, OCRClient: ocr}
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
}

func phase3WithImages(t *testing.T, l *lab) {
	t.Helper()
	var err error
	l.c, err = l.c.WithPostImages(context.Background(), phase3FakeValidator{})
	if err != nil {
		t.Fatal(err)
	}
}

func phase3WithComments(t *testing.T, l *lab) {
	t.Helper()
	cfg := CommentConfig{}
	cfg.KeyKey, _ = random32()
	cfg.FingerprintKey, _ = random32()
	var err error
	l.c, err = l.c.WithComments(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
}

func phase3PublishPost(t *testing.T, l *lab, bearer [32]byte, identity uuid.UUID, channel, title, body string, tags []string) string {
	t.Helper()
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body, intent.Tags = channel, title, body, tags
	created := postTestCommand(t, l, bearer, postTestKey(t), intent)
	postTestPublish(t, l)
	return created.PostID
}

func phase3PublishImagePost(t *testing.T, l *lab, bearer [32]byte, identity uuid.UUID, channel, title, body string, tags []string, image []byte) string {
	t.Helper()
	sum := sha256.Sum256(image)
	selection := postmedia.Selection{
		MediaID: uuid.NewString(), SHA256: hex.EncodeToString(sum[:]), ByteLength: len(image),
		MIME: "image/png", Width: 1, Height: 1,
	}
	intent := postTestIntent(t, l, identity)
	intent.ChannelID, intent.Title, intent.Body, intent.Tags = channel, title, body, tags
	intent.Images = []postmedia.Selection{selection}
	created := postTestCommand(t, l, bearer, postTestKey(t), intent)
	grant := imageGrant(t, l, bearer, created, selection.MediaID)
	imageUpload(t, l, created, selection, grant, image)
	postTestPublish(t, l)
	return created.PostID
}

func TestPhase3FiltersFacetsReasonsUserSearchAndInsightsPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		FiltersEnabled: true, FacetsEnabled: true, UserSearchEnabled: true,
		FeedbackEnabled: true, FeedbackOpsEnabled: true, SuggestionsEnabled: true, SuggestionMinCount: 1,
	}
	phase3EnableSearch(t, l, cfg, nil)
	phase3WithImages(t, l)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p3_owner")
	owner2 := sessionTestAccount(t, l, "p3_owner2")
	reader := sessionTestAccount(t, l, "p3_reader")
	admin := moderationActor(t, l, "p3_admin", "ADMIN")
	channels := feedTestChannels(t, l)
	identity1 := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "数学作者甲").IdentityID
	identity2 := identityChange(t, l.c, owner2.SessionToken, "CREATE", uuid.Nil, "数学作者乙").IdentityID
	_ = identityChange(t, l.c, owner2.SessionToken, "CREATE", uuid.Nil, "数学无帖作者")

	oldPost := phase3PublishPost(t, l, owner.SessionToken, identity1, channels[0], "高数教材旧书", "高等数学 旧版 线性代数", []string{"教材", "数学"})
	time.Sleep(20 * time.Millisecond)
	cutoff := time.Now().UTC()
	imgPost1 := phase3PublishImagePost(t, l, owner.SessionToken, identity1, channels[0], "线代教材新书", "线性代数 附笔记", []string{"教材"}, []byte("fake-image-one"))
	imgPost2 := phase3PublishImagePost(t, l, owner2.SessionToken, identity2, channels[0], "教材习题册", "高等数学 习题", []string{"教材", "数学"}, []byte("fake-image-two"))
	noticePost := phase3PublishPost(t, l, owner2.SessionToken, identity2, channels[1], "校园通知", "图书馆开放时间调整 教材领取", []string{"通知"})
	hiddenPost := phase3PublishPost(t, l, owner.SessionToken, identity1, channels[0], "高数教材隐藏", "隐藏内容 教材", []string{"教材"})
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, hiddenPost)

	page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 20, Filters: posts.SearchFilters{PublishedAfter: &cutoff},
	})
	if indexOfID(page.Items, oldPost) >= 0 || indexOfID(page.Items, hiddenPost) >= 0 {
		t.Fatalf("time filter/hidden leak: %+v", page.Items)
	}
	if indexOfID(page.Items, imgPost1) < 0 || indexOfID(page.Items, imgPost2) < 0 || indexOfID(page.Items, noticePost) < 0 {
		t.Fatalf("time filter missing recent matches: %+v", page.Items)
	}
	noImages := false
	page, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 20, Filters: posts.SearchFilters{HasImages: &noImages},
	})
	if indexOfID(page.Items, imgPost1) >= 0 || indexOfID(page.Items, imgPost2) >= 0 || indexOfID(page.Items, oldPost) < 0 || indexOfID(page.Items, noticePost) < 0 {
		t.Fatalf("hasImages=false filter wrong: %+v", page.Items)
	}
	hasImages := true
	page, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 20,
		Filters: posts.SearchFilters{Tags: []string{"数学"}, HasImages: &hasImages},
	})
	if indexOfID(page.Items, imgPost2) < 0 || indexOfID(page.Items, imgPost1) >= 0 || indexOfID(page.Items, noticePost) >= 0 {
		t.Fatalf("tag+image filter wrong: %+v", page.Items)
	}

	facetPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 20, IncludeFacets: true,
		Filters: posts.SearchFilters{HasImages: &hasImages},
	})
	if facetPage.Facets == nil || facetPage.Facets.Total < 2 || facetPage.Facets.HasImages == nil || facetPage.Facets.HasImages.With < 2 || facetPage.Facets.HasImages.Without < 1 {
		t.Fatalf("facets wrong: %+v", facetPage.Facets)
	}
	foundTag := false
	for _, tag := range facetPage.Facets.Tags {
		if tag.Value == "教材" && tag.Count >= 2 {
			foundTag = true
		}
	}
	if !foundTag {
		t.Fatalf("tag facet missing: %+v", facetPage.Facets.Tags)
	}

	// Cursor binds structured filters: continuation with the same filter works,
	// changing filters with the old cursor is rejected.
	first, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 1, Filters: posts.SearchFilters{HasImages: &hasImages},
	})
	if len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("expected lookahead cursor: %+v", first)
	}
	second, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 1, Cursor: *first.NextCursor, Filters: posts.SearchFilters{HasImages: &hasImages},
	})
	if len(second.Items) != 1 || second.Items[0].PostID == first.Items[0].PostID {
		t.Fatalf("filtered continuation wrong: %+v", second)
	}
	_, err = l.c.SearchPosts(ctx, reader.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 1, Cursor: *first.NextCursor,
	})
	if !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("filter change with old cursor not rejected: %v", err)
	}

	// Opt-in reasons/snippet source without internal scores.
	reasonPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "线性代数", Limit: 10, IncludeExplanation: true, IncludeReasons: true,
	})
	idx := indexOfID(reasonPage.Items, imgPost1)
	if idx < 0 || reasonPage.Items[idx].Explanation == nil {
		t.Fatalf("reason explanation missing: %+v", reasonPage.Items)
	}
	ex := reasonPage.Items[idx].Explanation
	if ex.SnippetSource != posts.SearchReasonBody || len(ex.Reasons) == 0 || ex.Snippet == "" {
		t.Fatalf("unexpected explanation: %+v", ex)
	}
	legacyExp, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "线性代数", Limit: 10, IncludeExplanation: true,
	})
	idx = indexOfID(legacyExp.Items, imgPost1)
	if idx < 0 || legacyExp.Items[idx].Explanation == nil || len(legacyExp.Items[idx].Explanation.Reasons) != 0 || legacyExp.Items[idx].Explanation.SnippetSource != "" {
		t.Fatalf("legacy explanation leaked reason fields: %+v", legacyExp.Items[idx].Explanation)
	}

	// Admin debug view/export shows query type, sources, filtered reasons and
	// writes an export_diagnostics audit row.
	debugResp, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{
		Keyword: "教材", Limit: 10, Sort: posts.SearchRelevance,
		Filters: posts.SearchFilters{HasImages: &hasImages}, DebugExport: true,
	}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	dbg, ok := debugResp.Value.(*HybridSearchDebug)
	if !ok || !dbg.Exported || dbg.GeneratedAt == "" || dbg.QueryType == "" || dbg.Filters == nil || dbg.FilterKey == "" {
		t.Fatalf("debug export metadata missing: %+v", debugResp.Value)
	}
	if len(dbg.FilteredCandidates) == 0 {
		t.Fatalf("debug filtered candidates missing: %+v", dbg)
	}
	foundFiltered := false
	for _, item := range dbg.FilteredCandidates {
		if (item.PostID == oldPost || item.PostID == noticePost) && len(item.Reasons) > 0 {
			foundFiltered = true
		}
	}
	if !foundFiltered {
		t.Fatalf("debug filtered candidates wrong: %+v", dbg.FilteredCandidates)
	}
	foundSources := false
	for _, cand := range dbg.FusedCandidates {
		if len(cand.Sources) > 0 {
			foundSources = true
		}
	}
	if !foundSources {
		t.Fatalf("debug candidate sources missing: %+v", dbg.FusedCandidates)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE action='export_diagnostics'`); n != 1 {
		t.Fatalf("diagnostic export audit rows=%d", n)
	}

	// User/author search: only active public identities with a visible anchor
	// post; no-post identity is excluded; blocks exclude authors.
	userResp, err := l.c.SearchUsers(ctx, reader.SessionToken, posts.UserSearchInput{Keyword: "数学作者", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	userPage := userResp.Value.(posts.UserSearchPage)
	if len(userPage.Items) != 2 {
		t.Fatalf("user search expected 2 authors: %+v", userPage.Items)
	}
	for _, item := range userPage.Items {
		if item.Author.State != "ACTIVE" || item.AnchorPostID == "" || item.Author.Nickname == "数学无帖作者" {
			t.Fatalf("user search privacy/visibility failure: %+v", item)
		}
	}
	userPage1, err := l.c.SearchUsers(ctx, reader.SessionToken, posts.UserSearchInput{Keyword: "数学作者", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	up1 := userPage1.Value.(posts.UserSearchPage)
	if len(up1.Items) != 1 || up1.NextCursor == nil {
		t.Fatalf("user search cursor missing: %+v", up1)
	}
	userPage2, err := l.c.SearchUsers(ctx, reader.SessionToken, posts.UserSearchInput{Keyword: "数学作者", Limit: 1, Cursor: *up1.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	up2 := userPage2.Value.(posts.UserSearchPage)
	if len(up2.Items) != 1 || up2.Items[0].Author.Nickname == up1.Items[0].Author.Nickname {
		t.Fatalf("user search continuation wrong: %+v", up2)
	}
	if _, err := l.c.BlockPostAuthor(ctx, reader.SessionToken, oldPost); err != nil {
		t.Fatal(err)
	}
	blockedResp, err := l.c.SearchUsers(ctx, reader.SessionToken, posts.UserSearchInput{Keyword: "数学作者", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	blockedPage := blockedResp.Value.(posts.UserSearchPage)
	if len(blockedPage.Items) != 1 || blockedPage.Items[0].Author.Nickname != "数学作者乙" {
		t.Fatalf("blocked author returned by user search: %+v", blockedPage.Items)
	}

	// Feedback loop: zero-result query persists aggregate trend/candidate and
	// supports audited review -> dictionary publish and anonymized eval export.
	zeroKeyword := "无结果关键词abc"
	zeroPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: zeroKeyword, Limit: 10})
	if len(zeroPage.Items) != 0 {
		t.Fatalf("expected zero results: %+v", zeroPage.Items)
	}
	waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_trends WHERE term=$1 AND zero_count>=1`, 1, zeroKeyword)
	waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_candidates WHERE term=$1 AND zero_count>=1`, 1, zeroKeyword)
	// Record a click event for another keyword so dashboard has both click and no-click queries.
	pos := 0
	clickResp, err := l.c.RecordSearchFeedback(ctx, reader.SessionToken, SearchFeedbackInput{
		Event: "click", Keyword: "教材", PostID: imgPost1, Mode: "hybrid", Position: &pos,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ack, ok := clickResp.Value.(posts.SearchFeedbackAck); !ok || !ack.Recorded {
		t.Fatalf("feedback ack missing: %+v", clickResp.Value)
	}
	suggestResp, err := l.c.SuggestPostSearches(ctx, reader.SessionToken, posts.PostSearchSuggestionInput{Prefix: "无结果", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	suggestPage := suggestResp.Value.(posts.SearchSuggestionPage)
	if len(suggestPage.Items) == 0 || suggestPage.Items[0].Query != zeroKeyword || suggestPage.Items[0].Count < 1 {
		t.Fatalf("prefix suggestion wrong: %+v", suggestPage)
	}
	dashResp, err := l.c.ManageSearchInsights(ctx, admin.SessionToken, SearchInsightsInput{Action: "dashboard", WindowDays: 30, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	dash := dashResp.Value.(map[string]any)
	dashMetrics := dash["metrics"].(map[string]any)
	if dashMetrics["searches"].(int64) < 1 || dashMetrics["noClickQueries"].(int64) < 1 {
		t.Fatalf("dashboard metrics wrong: %+v", dashMetrics)
	}
	candResp, err := l.c.ManageSearchInsights(ctx, admin.SessionToken, SearchInsightsInput{Action: "candidates", Status: "pending", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	cands := candResp.Value.(map[string]any)["candidates"].([]map[string]any)
	var targetHash string
	for _, cand := range cands {
		if cand["term"] == zeroKeyword {
			targetHash = cand["querySha256"].(string)
		}
	}
	if targetHash == "" {
		t.Fatalf("zero-result candidate missing: %+v", cands)
	}
	if _, err := l.c.ManageSearchInsights(ctx, admin.SessionToken, SearchInsightsInput{
		Action: "review", QuerySha256: targetHash, Decision: "approve", Note: "确认候选词",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.c.ManageSearchInsights(ctx, admin.SessionToken, SearchInsightsInput{
		Action: "promote", QuerySha256: targetHash, EntryID: "p3_candidate", Standard: "无结果关键词",
		Aliases: []string{zeroKeyword}, Description: "阶段三候选发布",
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_dictionary_entries WHERE entry_id='p3_candidate' AND enabled`); n != 1 {
		t.Fatal("promoted dictionary entry missing")
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_debug_audit WHERE action IN ('candidate_review','candidate_promote')`); n < 2 {
		t.Fatal("candidate review/promote audit missing")
	}
	exportResp, err := l.c.ManageSearchInsights(ctx, admin.SessionToken, SearchInsightsInput{Action: "export_eval", WindowDays: 30, MinCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	exported := exportResp.Value.(map[string]any)
	if exported["privacy"] == "" {
		t.Fatalf("export metadata missing: %+v", exported)
	}
	items := exported["items"].([]map[string]any)
	foundExport := false
	for _, item := range items {
		if item["query"] == zeroKeyword {
			foundExport = true
			if strings.Contains(strings.ToLower(item["query"].(string)), "account") {
				t.Fatal("unexpected account field in export")
			}
		}
	}
	if !foundExport {
		t.Fatalf("aggregate export missing zero query: %+v", items)
	}
}
