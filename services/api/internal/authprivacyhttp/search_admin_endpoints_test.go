package authprivacyhttp

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

type searchAdminHTTPBackend struct {
	*httpTestCommunity
	debugCalls   int
	debugQuery   posts.SearchQuery
	debugMode    string
	rolloutCalls int
	rolloutOn    bool
	rolloutPct   int
	rolloutAccts []string
	rolloutErr   error
	metricsCalls int
	dictCalls    int
	dictInput    authprivacy.SearchDictionaryInput
	expCalls     int
	expEnabled   bool
	expPercent   int
	expAccounts  []string
	expName      string
}

func (f *searchAdminHTTPBackend) response(value any) (authprivacy.PostResponse, error) {
	return authprivacy.PostResponse{Value: value, ExpiresAt: postHTTPTime.Add(time.Hour), ServerTime: postHTTPTime}, nil
}
func (f *searchAdminHTTPBackend) DebugSearch(_ context.Context, _ [32]byte, query posts.SearchQuery, mode string) (authprivacy.PostResponse, error) {
	f.debugCalls++
	f.debugQuery, f.debugMode = query, mode
	return f.response(map[string]any{"mode": "hybrid", "degraded": false, "lexCount": 2, "semCount": 1, "fusedCount": 2, "params": map[string]any{"rrfK": 60}, "stagesMs": map[string]any{"embedding": 0.1}})
}
func (f *searchAdminHTTPBackend) SetSearchRuntimeAudited(_ context.Context, _ [32]byte, enabled bool, percent int, accounts []string) (authprivacy.PostResponse, error) {
	f.rolloutCalls++
	f.rolloutOn, f.rolloutPct, f.rolloutAccts = enabled, percent, accounts
	if f.rolloutErr != nil {
		return authprivacy.PostResponse{}, f.rolloutErr
	}
	return f.response(map[string]any{"enabled": enabled, "rolloutPercent": percent, "accountCount": len(accounts)})
}
func (f *searchAdminHTTPBackend) ReadSearchAdminMetrics(_ context.Context, _ [32]byte) (authprivacy.PostResponse, error) {
	f.metricsCalls++
	return f.response(map[string]any{"metrics": map[string]any{"searchTotal": 0}, "alerts": []any{}, "queueBacklog": 0, "queueOldestAgeSec": 0, "deadTasks": 0})
}

func TestSearchAdminHTTPContract(t *testing.T) {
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
	handler := endpoints.Public
	// Authentication, method and strict input checks.
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{http.MethodGet, searchDebugPath, "", 405, "MALFORMED_REQUEST"},
		{http.MethodPost, searchDebugPath, `{"keyword":"自习","mode":"popular"}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, searchDebugPath, `{"keyword":"自习","limit":51}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, searchDebugPath, `{"keyword":"自习","extra":1}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, searchRolloutPath, `{"enabled":true,"rolloutPercent":101}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, searchRolloutPath, `{"enabled":true,"rolloutPercent":5,"accountIds":["bad"]}`, 400, "MALFORMED_REQUEST"},
		{http.MethodPost, searchMetricsPath, `{"extra":1}`, 400, "MALFORMED_REQUEST"},
	} {
		w := postHTTPRequest(handler, tc.method, tc.path, tc.body, postHTTPHeaders(false))
		postHTTPCheckError(t, w, tc.status, tc.code)
	}
	w := postHTTPRequest(handler, http.MethodPost, searchDebugPath, `{"keyword":"自习"}`, http.Header{})
	postHTTPCheckError(t, w, 401, "AUTHENTICATION_FAILED")
	if admin.debugCalls+admin.rolloutCalls+admin.metricsCalls != 0 {
		t.Fatal("invalid admin request reached backend")
	}
	// Valid debug request: fields forwarded, response headers present, no raw keyword echoed.
	w = postHTTPRequest(handler, http.MethodPost, searchDebugPath, `{"keyword":" 自习 ","channelId":"`+postHTTPChannel+`","sort":"latest","limit":1,"mode":"hybrid"}`, postHTTPHeaders(false))
	if w.Code != 200 || w.Header().Get("Session-Expires-At") == "" || w.Header().Get("Server-Time") == "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("debug response envelope: %d %v", w.Code, w.Header())
	}
	if admin.debugCalls != 1 || admin.debugQuery.Keyword != "自习" || admin.debugQuery.ChannelID != postHTTPChannel || admin.debugQuery.Sort != posts.SearchLatest || admin.debugQuery.Limit != 1 || admin.debugMode != "hybrid" {
		t.Fatalf("debug forwarding: calls=%d query=%+v mode=%q", admin.debugCalls, admin.debugQuery, admin.debugMode)
	}
	if strings.Contains(w.Body.String(), "自习") || !strings.Contains(w.Body.String(), `"fusedCount":2`) {
		t.Fatalf("debug response leaked keyword or missed diagnostics: %s", w.Body.String())
	}
	// Rollout update.
	w = postHTTPRequest(handler, http.MethodPost, searchRolloutPath, `{"enabled":true,"rolloutPercent":5,"accountIds":["`+postHTTPIdentity+`"]}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.rolloutCalls != 1 || !admin.rolloutOn || admin.rolloutPct != 5 || len(admin.rolloutAccts) != 1 || admin.rolloutAccts[0] != postHTTPIdentity {
		t.Fatalf("rollout request: %d %+v", w.Code, admin)
	}
	// Runtime configuration rejection maps to an explicit 400, not 503.
	admin.rolloutErr = &authprivacy.PostError{Code: "SEARCH_CONFIGURATION_INVALID", Status: 400}
	w = postHTTPRequest(handler, http.MethodPost, searchRolloutPath, `{"enabled":true,"rolloutPercent":5}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 400, "SEARCH_CONFIGURATION_INVALID")
	// Enabling before vector prewarm returns 409 rather than running configure inside the Gate.
	admin.rolloutErr = &authprivacy.PostError{Code: "SEARCH_NOT_PREWARMED", Status: 409}
	w = postHTTPRequest(handler, http.MethodPost, searchRolloutPath, `{"enabled":true,"rolloutPercent":5}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 409, "SEARCH_NOT_PREWARMED")
	admin.rolloutErr = nil
	// Metrics read.
	w = postHTTPRequest(handler, http.MethodPost, searchMetricsPath, `{}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.metricsCalls != 1 || !strings.Contains(w.Body.String(), `"queueBacklog":0`) {
		t.Fatalf("metrics request: %d %s", w.Code, w.Body.String())
	}
	// Moderation-disabled path rejects the admin routes.
	disabled := &moderationDisabledBackend{}
	endpoints, err = NewCommunityEndpoints(CommunityOptions{
		Posts: &searchHTTPBackend{}, Backend: disabled, Passwords: httpTestPasswords{backend: base}, Limits: httpTestLimits(),
		InternalPeer: PeerIdentity{Environment: "lab", Service: VerifierService, Roots: pki.roots},
	})
	if err != nil {
		t.Fatal(err)
	}
	w = postHTTPRequest(endpoints.Public, http.MethodPost, searchDebugPath, `{"keyword":"a"}`, postHTTPHeaders(false))
	postHTTPCheckError(t, w, 503, "SERVICE_UNAVAILABLE")
}

type moderationDisabledBackend struct{ *httpTestCommunity }

func (*moderationDisabledBackend) ModerationEnabled() bool { return false }

func (f *searchAdminHTTPBackend) ManageSearchDictionary(_ context.Context, _ [32]byte, input authprivacy.SearchDictionaryInput) (authprivacy.PostResponse, error) {
	f.dictCalls++
	f.dictInput = input
	return f.response(map[string]any{"action": input.Action, "dictionaryVersion": "builtin-v1:test"})
}
func (f *searchAdminHTTPBackend) SetSearchExperimentAudited(_ context.Context, _ [32]byte, enabled bool, percent int, accounts []string, name string) (authprivacy.PostResponse, error) {
	f.expCalls++
	f.expEnabled, f.expPercent, f.expAccounts, f.expName = enabled, percent, accounts, name
	return f.response(map[string]any{"enabled": enabled, "treatmentPercent": percent, "accountCount": len(accounts), "name": name})
}

func TestSearchAdminPhase2DictionaryAndExperimentHTTPContract(t *testing.T) {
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
	handler := endpoints.Public
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, searchDictionaryPath, "", 405},
		{http.MethodPost, searchDictionaryPath, `{"action":"delete"}`, 400},
		{http.MethodPost, searchDictionaryPath, `{"action":"upsert"}`, 400},
		{http.MethodPost, searchDictionaryPath, `{"action":"upsert","entryId":"bad id","standard":"x"}`, 400},
		{http.MethodPost, searchDictionaryPath, `{"action":"upsert","entryId":"ok","standard":"词","pinyin":["Bad-Sound"]}`, 400},
		{http.MethodPost, searchDictionaryPath, `{"action":"list","extra":1}`, 400},
		{http.MethodPost, searchExperimentPath, `{"enabled":true}`, 400},
		{http.MethodPost, searchExperimentPath, `{"enabled":true,"treatmentPercent":101}`, 400},
		{http.MethodPost, searchExperimentPath, `{"enabled":true,"treatmentPercent":5,"accountIds":["bad"]}`, 400},
		{http.MethodPost, searchExperimentPath, `{"enabled":true,"treatmentPercent":5,"name":"` + strings.Repeat("x", 65) + `"}`, 400},
	} {
		w := postHTTPRequest(handler, tc.method, tc.path, tc.body, postHTTPHeaders(false))
		postHTTPCheckError(t, w, tc.status, "MALFORMED_REQUEST")
	}
	if admin.dictCalls+admin.expCalls != 0 {
		t.Fatal("invalid admin phase2 request reached backend")
	}
	enabled := true
	w := postHTTPRequest(handler, http.MethodPost, searchDictionaryPath,
		`{"action":"upsert","entryId":"custom_term","standard":"专属词","aliases":["别名"],"pinyin":["zhuanshuci"],"initials":["zsc"],"courseCode":"CS101","category":"学习","enabled":true,"description":"add"}`,
		postHTTPHeaders(false))
	if w.Code != 200 || admin.dictCalls != 1 || admin.dictInput.Action != "upsert" || admin.dictInput.EntryID != "custom_term" ||
		admin.dictInput.Standard != "专属词" || len(admin.dictInput.Aliases) != 1 || admin.dictInput.Enabled == nil || *admin.dictInput.Enabled != enabled {
		t.Fatalf("dictionary upsert forwarding: code=%d %s input=%+v", w.Code, w.Body.String(), admin.dictInput)
	}
	_ = enabled
	w = postHTTPRequest(handler, http.MethodPost, searchDictionaryPath, `{"action":"list"}`, postHTTPHeaders(false))
	if w.Code != 200 || admin.dictCalls != 2 || admin.dictInput.Action != "list" {
		t.Fatalf("dictionary list: code=%d %s", w.Code, w.Body.String())
	}
	w = postHTTPRequest(handler, http.MethodPost, searchExperimentPath,
		`{"enabled":true,"treatmentPercent":25,"accountIds":["`+postHTTPIdentity+`"],"name":"phase2"}`,
		postHTTPHeaders(false))
	if w.Code != 200 || admin.expCalls != 1 || !admin.expEnabled || admin.expPercent != 25 || len(admin.expAccounts) != 1 || admin.expName != "phase2" {
		t.Fatalf("experiment forwarding: code=%d %s", w.Code, w.Body.String())
	}
	// Unauthenticated admin phase2 endpoints are rejected.
	w = postHTTPRequest(handler, http.MethodPost, searchDictionaryPath, `{"action":"list"}`, http.Header{})
	postHTTPCheckError(t, w, 401, "AUTHENTICATION_FAILED")
}
