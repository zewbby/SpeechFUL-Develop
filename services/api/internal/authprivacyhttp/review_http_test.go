package authprivacyhttp

import (
	"net/http"
	"strings"
	"testing"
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
