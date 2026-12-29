package authprivacyhttp

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

type searchHTTPBackend struct {
	postHTTPBackend
	search     posts.SearchQuery
	scope      string
	change     posts.SearchHistoryChange
	searchMode string
	feedback   authprivacy.SearchFeedbackInput
}

func (f *searchHTTPBackend) SearchPosts(_ context.Context, bearer [32]byte, query posts.SearchQuery) (authprivacy.PostResponse, error) {
	f.calls++
	f.bearer, f.search = bearer, query
	response, err := f.response(posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}})
	response.SearchMode = f.searchMode
	return response, err
}

func (f *searchHTTPBackend) ReadPostSearchHistory(_ context.Context, bearer [32]byte, channelID string) (authprivacy.PostResponse, error) {
	f.calls++
	f.bearer, f.scope = bearer, channelID
	return f.response(posts.SearchHistory{Items: []string{"自习"}})
}

func (f *searchHTTPBackend) ChangePostSearchHistory(_ context.Context, bearer [32]byte, input posts.SearchHistoryChange) (authprivacy.PostResponse, error) {
	f.calls++
	f.bearer, f.change = bearer, input
	return f.response(posts.SearchHistory{Items: []string{}})
}

func TestPostSearchHTTPContract(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &searchHTTPBackend{}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public
	for _, tc := range []struct {
		method, path, input string
	}{
		{http.MethodPost, postSearchPath, `{"keyword":" 自习 ","channelId":"` + postHTTPChannel + `","sort":"latest","limit":1,"recordHistory":true}`},
		{http.MethodGet, postSearchHistoryPath + "?channelId=" + postHTTPChannel, ""},
		{http.MethodPost, postSearchHistoryPath, `{"action":"remove","keyword":" 自习 "}`},
	} {
		w := postHTTPRequest(handler, tc.method, tc.path, tc.input, postHTTPHeaders(false))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Session-Expires-At") == "" || w.Header().Get("Server-Time") == "" {
			t.Fatalf("%s %s did not return an authorized private response: %d", tc.method, tc.path, w.Code)
		}
	}
	if backend.calls != 3 || backend.bearer[0] != 7 ||
		!reflect.DeepEqual(backend.search, posts.SearchQuery{Keyword: "自习", ChannelID: postHTTPChannel, Sort: posts.SearchLatest, Limit: 1, RecordHistory: true}) ||
		backend.scope != postHTTPChannel || backend.change != (posts.SearchHistoryChange{Action: "remove", Keyword: "自习"}) {
		t.Fatal("search routing, normalization, or authority forwarding differs from the contract")
	}
	for _, tc := range []struct {
		method, path, input string
		status              int
		code                string
	}{
		{http.MethodGet, postSearchPath, "", 405, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"  "}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"a","keyword":"b"}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"a","accountId":"other"}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"a","sort":"popular"}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"a","cursor":"AA","recordHistory":true}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchPath, `{"keyword":"a","cursor":"!"}`, 400, "CURSOR_INVALID"},
		{http.MethodGet, postSearchHistoryPath + "?channelId=" + postHTTPChannel + "&", "", 400, "MALFORMED_REQUEST"},
		{http.MethodGet, postSearchHistoryPath + "?accountId=other", "", 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchHistoryPath, `{"action":"clear","keyword":"a"}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, postSearchHistoryPath, `{"action":"remove"}`, 400, "MALFORMED_REQUEST"},
	} {
		w := postHTTPRequest(handler, tc.method, tc.path, tc.input, postHTTPHeaders(false))
		postHTTPCheckError(t, w, tc.status, tc.code)
	}
	headers := postHTTPHeaders(false)
	headers.Del("Authorization")
	w := postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"a"}`, headers)
	postHTTPCheckError(t, w, 401, "AUTHENTICATION_FAILED")
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"a"}`, postHTTPHeaders(true))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	if backend.calls != 3 {
		t.Fatal("invalid request reached search backend")
	}

	backend.value = posts.SearchHistory{Items: []string{"KEY", "key"}}
	w = postHTTPRequest(handler, http.MethodGet, postSearchHistoryPath, "", postHTTPHeaders(false))
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}}
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"a","channelId":"`+postHTTPIdentity+`"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
}

func TestPostSearchHTTPModeHeaderAndExplanation(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &searchHTTPBackend{}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public
	// Default header is lexical_only even on a malformed request.
	w := postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"a","mode":"popular"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	if w.Header().Get("X-Search-Mode") != "lexical_only" {
		t.Fatalf("missing default search mode header: %q", w.Header().Get("X-Search-Mode"))
	}
	if backend.calls != 0 {
		t.Fatal("invalid mode reached backend")
	}
	// Valid mode is forwarded and response header reflects backend mode.
	backend.searchMode = "hybrid"
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习","mode":"hybrid"}`, postHTTPHeaders(false))
	if w.Code != 200 || w.Header().Get("X-Search-Mode") != "hybrid" || backend.search.Mode != "hybrid" {
		t.Fatalf("mode forwarding/header: code=%d header=%q query=%+v", w.Code, w.Header().Get("X-Search-Mode"), backend.search)
	}
	// Explicit lexical is forwarded.
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习","mode":"lexical"}`, postHTTPHeaders(false))
	if w.Code != 200 || backend.search.Mode != "lexical" {
		t.Fatalf("lexical mode not forwarded: %d %+v", w.Code, backend.search)
	}
	// Explanation is opt-in: the default response omits the new field so legacy
	// strict DTO clients remain compatible even if a backend emits it.
	card := postHTTPCard()
	card.Explanation = &posts.SearchExplanation{MatchedFields: []string{"title", "body"}, Snippet: "片段", Semantic: true}
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{card}}
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, postHTTPHeaders(false))
	if w.Code != 200 || strings.Contains(w.Body.String(), `"explanation"`) || backend.search.IncludeExplanation {
		t.Fatalf("default response leaked explanation: code=%d body=%s include=%v", w.Code, w.Body.String(), backend.search.IncludeExplanation)
	}
	explainHeaders := postHTTPHeaders(false)
	explainHeaders.Set("X-Search-Explanation", "v1")
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, explainHeaders)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"explanation"`) || !strings.Contains(w.Body.String(), `"matchedFields"`) || !backend.search.IncludeExplanation {
		t.Fatalf("opt-in explanation not returned: code=%d body=%s include=%v", w.Code, w.Body.String(), backend.search.IncludeExplanation)
	}
	badHeaders := postHTTPHeaders(false)
	badHeaders.Set("X-Search-Explanation", "v2")
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, badHeaders)
	postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	// Invalid explanation field is rejected by the closed DTO when opted in.
	bad := postHTTPCard()
	bad.Explanation = &posts.SearchExplanation{MatchedFields: []string{"body", "secret"}}
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{bad}}
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, explainHeaders)
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
	// Invalid backend mode header is rejected.
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}}
	backend.searchMode = "unexpected"
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
}

func TestPostSearchCORSExposeAndOptInPreflight(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &searchHTTPBackend{}
	backend.searchMode = "hybrid"
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		AllowedOrigins: []string{"https://client.example"},
		InternalPeer:   PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	headers := postHTTPHeaders(false)
	headers.Set("Origin", "https://client.example")
	headers.Set("X-Search-Explanation", "v1")
	w := postHTTPRequest(endpoints.Public, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, headers)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Access-Control-Expose-Headers"), "X-Search-Mode") ||
		w.Header().Get("Access-Control-Allow-Origin") != "https://client.example" {
		t.Fatalf("search CORS/headers: %d %v", w.Code, w.Header())
	}
	preflight := http.Header{
		"Origin":                         {"https://client.example"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"authorization, content-type, x-search-explanation"},
	}
	w = postHTTPRequest(endpoints.Public, http.MethodOptions, postSearchPath, "", preflight)
	if w.Code != http.StatusNoContent || !strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "x-search-explanation") {
		t.Fatalf("search opt-in preflight rejected: %d %v", w.Code, w.Header())
	}
}

func TestPostSearchRateLimitedCarriesModeHeader(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &searchHTTPBackend{}
	limits := NetworkLimits{Key: [32]byte{17}, MutationCapacity: 1, QueryCapacity: 1, Window: time.Minute, MaxEntries: 10}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: limits,
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := postHTTPRequest(endpoints.Public, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, postHTTPHeaders(false))
	if w.Code != 200 {
		t.Fatalf("first request: %d %s", w.Code, w.Body.String())
	}
	w = postHTTPRequest(endpoints.Public, http.MethodPost, postSearchPath, `{"keyword":"自习"}`, postHTTPHeaders(false))
	if w.Code != 429 || w.Header().Get("X-Search-Mode") != "lexical_only" {
		t.Fatalf("rate-limited search missing mode header: %d %v", w.Code, w.Header())
	}
}

func (f *searchHTTPBackend) RecordSearchFeedback(_ context.Context, bearer [32]byte, input authprivacy.SearchFeedbackInput) (authprivacy.PostResponse, error) {
	f.calls++
	f.bearer = bearer
	f.feedback = input
	return f.response(posts.SearchFeedbackAck{Recorded: true})
}

func TestPostSearchSuggestionOptInAndFeedbackEndpoint(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &searchHTTPBackend{}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		AllowedOrigins: []string{"https://client.example"},
		InternalPeer:   PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public
	page := posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}, Suggestion: "台灯"}
	backend.value = page
	// Default response strips the optional suggestion and never opts in.
	w := postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台登"}`, postHTTPHeaders(false))
	if w.Code != 200 || strings.Contains(w.Body.String(), `"suggestion"`) || backend.search.IncludeSuggestion {
		t.Fatalf("default response leaked suggestion: code=%d body=%s include=%v", w.Code, w.Body.String(), backend.search.IncludeSuggestion)
	}
	sugHeaders := postHTTPHeaders(false)
	sugHeaders.Set("X-Search-Suggestion", "v1")
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台登"}`, sugHeaders)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"suggestion":"台灯"`) || !backend.search.IncludeSuggestion {
		t.Fatalf("opt-in suggestion not returned: code=%d body=%s include=%v", w.Code, w.Body.String(), backend.search.IncludeSuggestion)
	}
	for _, value := range []string{"v2", "v1, v1"} {
		bad := postHTTPHeaders(false)
		bad.Set("X-Search-Suggestion", value)
		w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台登"}`, bad)
		postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	}
	// Backend suggestion without opt-in is stripped/not leaked.
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}}
	badPage := posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}, Suggestion: strings.Repeat("字", 101)}
	backend.value = badPage
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台登"}`, sugHeaders)
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
	// CORS preflight permits the suggestion header.
	preflight := http.Header{
		"Origin":                         {"https://client.example"},
		"Access-Control-Request-Method":  {"POST"},
		"Access-Control-Request-Headers": {"authorization, content-type, x-search-suggestion"},
	}
	w = postHTTPRequest(handler, http.MethodOptions, postSearchPath, "", preflight)
	if w.Code != http.StatusNoContent || !strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "x-search-suggestion") {
		t.Fatalf("suggestion preflight rejected: %d %v", w.Code, w.Header())
	}
	// Feedback endpoint forwards a validated bounded event.
	backend.value = posts.SearchFeedbackAck{Recorded: true}
	backend.feedback = authprivacy.SearchFeedbackInput{}
	feedbackBody := `{"event":"click","keyword":" 台灯 ","postId":"` + postHTTPIdentity + `","position":2,"dwellMs":500}`
	w = postHTTPRequest(handler, http.MethodPost, postSearchFeedbackPath, feedbackBody, postHTTPHeaders(false))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"recorded":true`) {
		t.Fatalf("feedback endpoint: code=%d body=%s", w.Code, w.Body.String())
	}
	if backend.feedback.Event != "click" || backend.feedback.Keyword != "台灯" || backend.feedback.PostID != postHTTPIdentity ||
		backend.feedback.Position == nil || *backend.feedback.Position != 2 || backend.feedback.DwellMs == nil || *backend.feedback.DwellMs != 500 {
		t.Fatalf("feedback forwarding: %+v", backend.feedback)
	}
	for _, input := range []string{
		`{"event":"unknown","keyword":"台灯"}`,
		`{"event":"click"}`,
		`{"event":"click","keyword":"台灯","position":101}`,
		`{"event":"click","keyword":"台灯","dwellMs":-1}`,
		`{"event":"click","keyword":"台灯","extra":1}`,
	} {
		w = postHTTPRequest(handler, http.MethodPost, postSearchFeedbackPath, input, postHTTPHeaders(false))
		postHTTPCheckError(t, w, 400, "MALFORMED_REQUEST")
	}
	w = postHTTPRequest(handler, http.MethodGet, postSearchFeedbackPath, "", postHTTPHeaders(false))
	postHTTPCheckError(t, w, 405, "MALFORMED_REQUEST")
}
