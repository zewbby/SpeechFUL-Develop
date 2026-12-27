package authprivacyhttp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

func TestSearchAdminPhase2PreflightAllowed(t *testing.T) {
	pki := newHTTPTestPKI(t)
	base := &httpTestCommunity{}
	admin := &searchAdminHTTPBackend{httpTestCommunity: base}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: &searchHTTPBackend{}, Backend: admin, Passwords: httpTestPasswords{backend: base}, Limits: httpTestLimits(),
		AllowedOrigins: []string{"https://client.example"},
		InternalPeer:   PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{searchDictionaryPath, searchExperimentPath, searchDebugPath} {
		headers := http.Header{
			"Origin":                         {"https://client.example"},
			"Access-Control-Request-Method":  {"POST"},
			"Access-Control-Request-Headers": {"authorization, content-type"},
		}
		w := postHTTPRequest(endpoints.Public, http.MethodOptions, path, "", headers)
		if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Methods") != http.MethodPost {
			t.Fatalf("search admin preflight %s rejected: %d %v", path, w.Code, w.Header())
		}
	}
}

func TestSearchSuggestionHeaderValidatedOnlyOnSearchRoute(t *testing.T) {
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
	// Non-search route ignores the search-only header instead of rejecting it.
	headers := postHTTPHeaders(false)
	headers.Set("X-Search-Suggestion", "v2")
	w := postHTTPRequest(handler, http.MethodGet, postSearchHistoryPath+"?channelId="+postHTTPChannel, "", headers)
	if w.Code != http.StatusOK {
		t.Fatalf("non-search route rejected X-Search-Suggestion: %d %s", w.Code, w.Body.String())
	}
	// Search route still rejects invalid suggestion values.
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"a"}`, headers)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "MALFORMED_REQUEST") {
		t.Fatalf("search route accepted invalid X-Search-Suggestion: %d %s", w.Code, w.Body.String())
	}
}

type feedbackDisabledHTTPBackend struct {
	*searchHTTPBackend
}

func (f *feedbackDisabledHTTPBackend) RecordSearchFeedback(context.Context, [32]byte, authprivacy.SearchFeedbackInput) (authprivacy.PostResponse, error) {
	return authprivacy.PostResponse{}, &authprivacy.PostError{Code: "SEARCH_FEEDBACK_DISABLED", Status: 409}
}

func TestSearchFeedbackDisabledHTTPErrorAndBoundSuggestion(t *testing.T) {
	pki := newHTTPTestPKI(t)
	community := &httpTestCommunity{}
	backend := &feedbackDisabledHTTPBackend{searchHTTPBackend: &searchHTTPBackend{}}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: backend, Backend: community, Passwords: httpTestPasswords{backend: community}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := endpoints.Public

	// Disabled feedback maps to 409 SEARCH_FEEDBACK_DISABLED without touching
	// any persistence path.
	w := postHTTPRequest(handler, http.MethodPost, postSearchFeedbackPath,
		`{"event":"click","keyword":"台灯","postId":"`+postHTTPIdentity+`","position":1}`,
		postHTTPHeaders(false))
	postHTTPCheckError(t, w, http.StatusConflict, "SEARCH_FEEDBACK_DISABLED")

	// A 100-rune suggestion is valid under the closed FeedPage DTO; 101 is not.
	headers := postHTTPHeaders(false)
	headers.Set("X-Search-Suggestion", "v1")
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}, Suggestion: strings.Repeat("字", 100)}
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台灯"}`, headers)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"suggestion":"`) {
		t.Fatalf("100-rune suggestion rejected: %d %s", w.Code, w.Body.String())
	}
	backend.value = posts.FeedPage{Items: []posts.PublicPostCard{postHTTPCard()}, Suggestion: strings.Repeat("字", 101)}
	w = postHTTPRequest(handler, http.MethodPost, postSearchPath, `{"keyword":"台灯"}`, headers)
	postHTTPCheckError(t, w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE")
}

func TestSearchExperimentDisableHTTPForwarding(t *testing.T) {
	pki := newHTTPTestPKI(t)
	base := &httpTestCommunity{}
	admin := &searchAdminHTTPBackend{httpTestCommunity: base}
	endpoints, err := NewCommunityEndpoints(CommunityOptions{
		Posts: &searchHTTPBackend{}, Backend: admin, Passwords: httpTestPasswords{backend: base}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := postHTTPRequest(endpoints.Public, http.MethodPost, searchExperimentPath,
		`{"enabled":false,"treatmentPercent":0,"name":"phase2"}`, postHTTPHeaders(false))
	if w.Code != http.StatusOK || admin.expCalls != 1 || admin.expEnabled {
		t.Fatalf("experiment disable forwarding: code=%d calls=%d enabled=%v body=%s", w.Code, admin.expCalls, admin.expEnabled, w.Body.String())
	}
}
