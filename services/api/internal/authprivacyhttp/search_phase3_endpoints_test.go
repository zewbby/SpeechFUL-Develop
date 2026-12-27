package authprivacyhttp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

type phase3HTTPBackend struct {
	*searchHTTPBackend
	suggestInput posts.PostSearchSuggestionInput
	userInput    posts.UserSearchInput
	commentInput posts.CommentSearchInput
	callsPhase3  int
}

func (f *phase3HTTPBackend) SearchPosts(ctx context.Context, bearer [32]byte, query posts.SearchQuery) (authprivacy.PostResponse, error) {
	f.calls++
	f.bearer, f.search = bearer, query
	value := f.value
	if value == nil {
		value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}}
	}
	response, err := f.response(value)
	response.SearchMode = f.searchMode
	return response, err
}

func (f *phase3HTTPBackend) SuggestPostSearches(_ context.Context, bearer [32]byte, in posts.PostSearchSuggestionInput) (authprivacy.PostResponse, error) {
	f.callsPhase3++
	f.suggestInput = in
	return f.response(posts.SearchSuggestionPage{Items: []posts.SearchSuggestionItem{{Query: "高数教材", Count: 4}}})
}

func (f *phase3HTTPBackend) SearchUsers(_ context.Context, bearer [32]byte, in posts.UserSearchInput) (authprivacy.PostResponse, error) {
	f.callsPhase3++
	f.userInput = in
	return f.response(posts.UserSearchPage{Items: []posts.UserSearchCard{{
		Author: posts.PublicAuthor{State: "ACTIVE", Nickname: "作者甲", Avatar: "default-v1"}, AnchorPostID: postHTTPPost,
	}}})
}

func (f *phase3HTTPBackend) SearchComments(_ context.Context, bearer [32]byte, in posts.CommentSearchInput) (authprivacy.PostResponse, error) {
	f.callsPhase3++
	f.commentInput = in
	return f.response(posts.CommentSearchPage{Items: []posts.CommentSearchCard{{
		CommentID: postHTTPPost, PostID: postHTTPPost, PostChannelID: postHTTPChannel, PostTitle: "帖子标题",
		Author:  posts.PublicAuthor{State: "ACTIVE", Nickname: "评论者", Avatar: "default-v1"},
		Snippet: "评论命中片段", HitSource: "comment", PublishedAt: postHTTPTime,
	}}})
}

func TestPhase3SearchHTTPFiltersFacetsReasonsAndNewRoutes(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &phase3HTTPBackend{searchHTTPBackend: &searchHTTPBackend{}}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		AllowedOrigins: []string{"https://client.example"},
		InternalPeer:   PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public
	card := postHTTPCard()
	page := posts.FeedPage{
		Items: []posts.PublicPostCard{card},
		Facets: &posts.SearchFacets{
			Total: 2, Tags: []posts.SearchFacetValue{{Value: "教材", Count: 2}},
			HasImages: &posts.SearchHasImagesFacet{With: 1, Without: 1},
		},
	}
	page.Items[0].Explanation = &posts.SearchExplanation{
		MatchedFields: []string{"body"}, Snippet: "正文片段", Semantic: false,
		Reasons: []string{"body", "ocr"}, SnippetSource: "ocr", OcrSnippet: "OCR命中片段",
	}
	backend.value = page
	headers := postHTTPHeaders(false)
	headers.Set("X-Search-Reasons", "v1")
	body := `{"keyword":" 教材 ","filters":{"publishedAfter":"2026-01-01T00:00:00+08:00","publishedBefore":"2026-12-31T23:59:59Z","tags":["Math"],"hasImages":true},"includeFacets":true}`
	w := postHTTPRequest(handler, http.MethodPost, postSearchPath, body, headers)
	if w.Code != 200 || !frontendContainsAll(w.Body.String(), `"facets"`, `"reasons":["body","ocr"]`, `"snippetSource":"ocr"`, `"ocrSnippet":"OCR命中片段"`) {
		t.Fatalf("phase3 search response wrong: %d %s", w.Code, w.Body.String())
	}
	if !backend.search.IncludeFacets || !backend.search.IncludeReasons || !backend.search.IncludeExplanation ||
		backend.search.Filters.HasImages == nil || !*backend.search.Filters.HasImages ||
		len(backend.search.Filters.Tags) != 1 || backend.search.Filters.Tags[0] != "math" ||
		backend.search.Filters.PublishedAfter == nil || backend.search.Filters.PublishedBefore == nil {
		t.Fatalf("filters/reasons not forwarded: %+v", backend.search)
	}
	// Legacy/default request strips all new optional fields.
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"教材"}`, postHTTPHeaders(false))
	if w.Code != 200 || strings.Contains(w.Body.String(), `"facets"`) || strings.Contains(w.Body.String(), `"reasons"`) || strings.Contains(w.Body.String(), `"explanation"`) {
		t.Fatalf("legacy search response leaked phase3 fields: %d %s", w.Code, w.Body.String())
	}
	// Invalid filter/header combinations.
	for _, tc := range []struct {
		body  string
		extra map[string]string
	}{
		{`{"keyword":"教材","filters":{"unknown":true}}`, nil},
		{`{"keyword":"教材","filters":{"publishedAfter":"not-a-time"}}`, nil},
		{`{"keyword":"教材","filters":{"publishedAfter":"2026-02-01T00:00:00Z","publishedBefore":"2026-01-01T00:00:00Z"}}`, nil},
		{`{"keyword":"教材","filters":{"tags":["a","b","c","d","e","f"]}}`, nil},
		{`{"keyword":"教材","filters":{"hasImages":"yes"}}`, nil},
		{`{"keyword":"教材","includeFacets":"yes"}`, nil},
		{`{"keyword":"教材"}`, map[string]string{"X-Search-Reasons": "v2"}},
	} {
		h := postHTTPHeaders(false)
		for k, v := range tc.extra {
			h.Set(k, v)
		}
		w = postHTTPRequest(handler, http.MethodPost, postSearchPath, tc.body, h)
		postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	}
	// CORS preflight permits X-Search-Reasons.
	preflight := http.Header{
		"Origin":                         {"https://client.example"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"authorization, content-type, x-search-reasons"},
	}
	w = postHTTPRequest(handler, http.MethodOptions, postSearchPath, "", preflight)
	if w.Code != http.StatusNoContent || !strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "x-search-reasons") {
		t.Fatalf("reasons preflight rejected: %d %v", w.Code, w.Header())
	}

	// Suggest endpoint.
	backend.value = nil
	w = postHTTPRequest(handler, http.MethodPost, postSearchSuggestPath, `{"prefix":" 高数 ","limit":3}`, postHTTPHeaders(false))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"query":"高数教材"`) || backend.suggestInput.Prefix != " 高数 " || backend.suggestInput.Limit != 3 {
		t.Fatalf("suggest endpoint: %d %s input=%+v", w.Code, w.Body.String(), backend.suggestInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, postSearchSuggestPath, `{"prefix":"x","extra":1}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	w = postHTTPRequest(handler, http.MethodGet, postSearchSuggestPath, "", postHTTPHeaders(false))
	postHTTPCheckError(t, w, 405, "MALFORMED_REQUEST")

	// User search endpoint.
	w = postHTTPRequest(handler, http.MethodPost, userSearchPath, `{"keyword":" 作者 ","limit":2}`, postHTTPHeaders(false))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"nickname":"作者甲"`) || backend.userInput.Keyword != "作者" || backend.userInput.Limit != 2 {
		t.Fatalf("user search endpoint: %d %s input=%+v", w.Code, w.Body.String(), backend.userInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, userSearchPath, `{"keywords":"作者"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")

	// Comment search endpoint.
	body = `{"keyword":" 评论 ","postId":"` + postHTTPPost + `","limit":1,"filters":{"hasImages":false}}`
	w = postHTTPRequest(handler, http.MethodPost, commentSearchPath, body, postHTTPHeaders(false))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"snippet":"评论命中片段"`) ||
		backend.commentInput.Keyword != "评论" || backend.commentInput.PostID != postHTTPPost || backend.commentInput.Limit != 1 ||
		backend.commentInput.Filters.HasImages == nil || *backend.commentInput.Filters.HasImages {
		t.Fatalf("comment search endpoint: %d %s input=%+v", w.Code, w.Body.String(), backend.commentInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, commentSearchPath, `{"keyword":"评论","sort":"random"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
}

func frontendContainsAll(body string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(body, part) {
			return false
		}
	}
	return true
}

type phase3AdminHTTPBackend struct {
	*searchAdminHTTPBackend
	insightsInput authprivacy.SearchInsightsInput
	ocrInput      authprivacy.SearchOCRInput
	indexInput    authprivacy.SearchIndexInput
}

func (f *phase3AdminHTTPBackend) ManageSearchInsights(_ context.Context, _ [32]byte, in authprivacy.SearchInsightsInput) (authprivacy.PostResponse, error) {
	f.insightsInput = in
	return f.response(map[string]any{"action": in.Action, "windowDays": in.WindowDays})
}
func (f *phase3AdminHTTPBackend) ManageSearchOCR(_ context.Context, _ [32]byte, in authprivacy.SearchOCRInput) (authprivacy.PostResponse, error) {
	f.ocrInput = in
	return f.response(map[string]any{"action": in.Action, "documents": 0})
}
func (f *phase3AdminHTTPBackend) ManageSearchIndex(_ context.Context, _ [32]byte, in authprivacy.SearchIndexInput) (authprivacy.PostResponse, error) {
	f.indexInput = in
	return f.response(map[string]any{"action": in.Action, "activeVersion": "v1"})
}

func TestPhase3SearchAdminHTTPInsightsOCRIndex(t *testing.T) {
	pki := newHTTPTestPKI(t)
	base := &httpTestCommunity{}
	admin := &phase3AdminHTTPBackend{searchAdminHTTPBackend: &searchAdminHTTPBackend{httpTestCommunity: base}}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: &searchHTTPBackend{}, Backend: admin, Passwords: httpTestPasswords{backend: base}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public
	w := postHTTPRequest(handler, http.MethodPost, searchInsightsPath, `{"action":"dashboard","windowDays":7}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.insightsInput.Action != "dashboard" || admin.insightsInput.WindowDays != 7 || !strings.Contains(w.Body.String(), `"windowDays":7`) {
		t.Fatalf("insights endpoint: %d %s %+v", w.Code, w.Body.String(), admin.insightsInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, searchInsightsPath, `{"action":"bad"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	w = postHTTPRequest(handler, http.MethodPost, searchOCRPath, `{"action":"status"}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.ocrInput.Action != "status" {
		t.Fatalf("OCR admin endpoint: %d %s %+v", w.Code, w.Body.String(), admin.ocrInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, searchOCRPath, `{"action":"correct","postId":"bad"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	w = postHTTPRequest(handler, http.MethodPost, searchIndexPath, `{"action":"status"}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.indexInput.Action != "status" || !strings.Contains(w.Body.String(), `"activeVersion":"v1"`) {
		t.Fatalf("index admin endpoint: %d %s %+v", w.Code, w.Body.String(), admin.indexInput)
	}
	w = postHTTPRequest(handler, http.MethodPost, searchIndexPath, `{"action":"delete"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	w = postHTTPRequest(handler, http.MethodPost, searchIndexPath, `{"action":"register","version":"v2","embeddingModel":"m","dimension":8193,"formatVersion":"v1","maxCodePoints":100}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
}
