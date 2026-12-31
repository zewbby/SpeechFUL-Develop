package authprivacyhttp

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
)

func TestHotRankRouteAndQueryParsing(t *testing.T) {
	route, err := parsePostRoute("/api/v1/feed/hot")
	if err != nil || route.kind != hotRankRoute || route.methods != "GET" {
		t.Fatalf("hot route = %+v, %v", route, err)
	}
	if !publicMethodAllowed(CommunityService, "/api/v1/feed/hot", http.MethodGet) ||
		publicMethodAllowed(CommunityService, "/api/v1/feed/hot", http.MethodPost) {
		t.Fatal("hot route method policy incorrect")
	}
	channel := uuid.NewString()
	valid := []struct {
		url     string
		channel string
		limit   int
		cursor  string
	}{
		{"/api/v1/feed/hot", "all", 20, ""},
		{"/api/v1/feed/hot?channel=all&limit=50&cursor=abc", "all", 50, "abc"},
		{"/api/v1/feed/hot?channel=" + channel + "&limit=1", channel, 1, ""},
	}
	for _, tc := range valid {
		r := httptest.NewRequest(http.MethodGet, tc.url, nil)
		query, err := parseHotRankQuery(r)
		if err != nil || query.Channel != tc.channel || query.Limit != tc.limit || query.Cursor != tc.cursor {
			t.Fatalf("query %s = %+v, %v", tc.url, query, err)
		}
	}
	invalid := []struct {
		url  string
		code string
	}{
		{"/api/v1/feed/hot?", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?unexpected=true", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?channel=bad", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?channel=" + strings.ToUpper(channel), "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?limit=0", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?limit=51", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?limit=01", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?limit=1&limit=2", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?channel=", "HOT_RANK_BAD_REQUEST"},
		{"/api/v1/feed/hot?cursor=", "HOT_RANK_CURSOR_INVALID"},
	}
	for _, tc := range invalid {
		r := httptest.NewRequest(http.MethodGet, tc.url, nil)
		_, err := parseHotRankQuery(r)
		var failure *authprivacy.PostError
		if !errors.As(err, &failure) || failure.Code != tc.code || failure.Status != 400 {
			t.Fatalf("query %s error = %v", tc.url, err)
		}
	}
	bodyRequest := httptest.NewRequest(http.MethodGet, "/api/v1/feed/hot", strings.NewReader("x"))
	if _, err := parseHotRankQuery(bodyRequest); err == nil {
		t.Fatal("GET body accepted")
	}
	// Cursor syntax is validated by the service, not percent-decoded into a
	// different code path; an oversized cursor is rejected early.
	long := "a" + strings.Repeat("b", 1024)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/feed/hot?cursor="+long, nil)
	_, err = parseHotRankQuery(request)
	var failure *authprivacy.PostError
	if !errors.As(err, &failure) || failure.Code != "HOT_RANK_CURSOR_INVALID" {
		t.Fatalf("oversized cursor error = %v", err)
	}
}

func TestStrictHotRankPageValidation(t *testing.T) {
	version := "001798656000:9e1dc550"
	bucketAt := "2026-12-30T18:40:00Z"
	postID := uuid.NewString()
	next := base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":1}`))
	page := authprivacy.HotRankPage{
		Version: version, BucketAt: bucketAt, ChannelID: "all",
		Items:      []authprivacy.HotRankItem{{Rank: 1, PostID: postID, Title: "标题", Views: 0}},
		NextCursor: &next,
	}
	route := postRoute{kind: hotRankRoute, limit: 20}
	if value, err := strictHotRank(page, route); err != nil || value == nil {
		t.Fatalf("valid hot rank page rejected: %v", err)
	}
	copyPage := func(change func(*authprivacy.HotRankPage)) authprivacy.HotRankPage {
		p := page
		p.Items = append([]authprivacy.HotRankItem(nil), page.Items...)
		change(&p)
		return p
	}
	invalid := map[string]authprivacy.HotRankPage{
		"bad_version":     copyPage(func(p *authprivacy.HotRankPage) { p.Version = "bad" }),
		"bad_bucket_at":   copyPage(func(p *authprivacy.HotRankPage) { p.BucketAt = "2026-12-30T18:40:01Z" }),
		"bad_bucket_time": copyPage(func(p *authprivacy.HotRankPage) { p.BucketAt = "bad" }),
		"bad_channel":     copyPage(func(p *authprivacy.HotRankPage) { p.ChannelID = "bad" }),
		"nil_items":       copyPage(func(p *authprivacy.HotRankPage) { p.Items = nil }),
		"rank_zero":       copyPage(func(p *authprivacy.HotRankPage) { p.Items[0].Rank = 0 }),
		"rank_order":      copyPage(func(p *authprivacy.HotRankPage) { p.Items[0].Rank = 2 }),
		"bad_post_id":     copyPage(func(p *authprivacy.HotRankPage) { p.Items[0].PostID = "bad" }),
		"empty_title":     copyPage(func(p *authprivacy.HotRankPage) { p.Items[0].Title = "" }),
		"negative_views":  copyPage(func(p *authprivacy.HotRankPage) { p.Items[0].Views = -1 }),
		"cursor_without_items": copyPage(func(p *authprivacy.HotRankPage) {
			p.Items = []authprivacy.HotRankItem{}
		}),
		"cursor_mismatch": copyPage(func(p *authprivacy.HotRankPage) {
			other := base64.RawURLEncoding.EncodeToString([]byte(`{"version":"` + version + `","last_rank":2}`))
			p.NextCursor = &other
		}),
	}
	for name, bad := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := strictHotRank(bad, route); !errors.Is(err, errMalformed) {
				t.Fatalf("invalid page accepted: %v", err)
			}
		})
	}
	if _, err := strictHotRank(page, postRoute{kind: hotRankRoute, limit: 0}); !errors.Is(err, errMalformed) {
		t.Fatal("zero route limit accepted")
	}
	twoItems := page
	twoItems.Items = append(append([]authprivacy.HotRankItem(nil), page.Items...),
		authprivacy.HotRankItem{Rank: 2, PostID: uuid.NewString(), Title: "第二", Views: 1})
	twoItems.NextCursor = nil
	if _, err := strictHotRank(twoItems, postRoute{kind: hotRankRoute, limit: 1}); !errors.Is(err, errMalformed) {
		t.Fatal("oversized page accepted")
	}
}

func TestHotRankErrorMappingAndHeaders(t *testing.T) {
	b := &boundary{}
	for _, tc := range []struct {
		failure  *authprivacy.PostError
		status   int
		code     string
		retry    string
		contains string
	}{
		{&authprivacy.PostError{Code: "HOT_RANK_BAD_REQUEST", Status: 400}, 400, "HOT_RANK_BAD_REQUEST", "", `"HOT_RANK_BAD_REQUEST"`},
		{&authprivacy.PostError{Code: "HOT_RANK_CURSOR_INVALID", Status: 400}, 400, "HOT_RANK_CURSOR_INVALID", "", `"HOT_RANK_CURSOR_INVALID"`},
		{&authprivacy.PostError{Code: "HOT_RANK_UNAVAILABLE", Status: 503, RetryAfter: 5}, 503, "HOT_RANK_UNAVAILABLE", "5", `"HOT_RANK_UNAVAILABLE"`},
	} {
		rec := httptest.NewRecorder()
		rec.Header().Set("Cache-Control", "private, no-store")
		rec.Header().Set("X-Hot-Rank-Version", "stale")
		b.postFailure(rec, tc.failure)
		if rec.Code != tc.status || rec.Header().Get("Retry-After") != tc.retry ||
			!strings.Contains(rec.Body.String(), tc.contains) ||
			rec.Header().Get("X-Hot-Rank-Version") != "" ||
			rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("failure %+v -> status=%d headers=%v body=%s", tc.failure, rec.Code, rec.Header(), rec.Body.String())
		}
	}
}
