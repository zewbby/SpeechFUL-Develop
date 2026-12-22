package authprivacyhttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

const (
	searchDebugPath   = "/api/v1/moderation/search-debug"
	searchRolloutPath = "/api/v1/moderation/search-rollout"
	searchMetricsPath = "/api/v1/moderation/search-metrics"
)

type SearchAdminBackend interface {
	DebugSearch(context.Context, [32]byte, posts.SearchQuery, string) (authprivacy.PostResponse, error)
	SetSearchRuntimeAudited(context.Context, [32]byte, bool, int, []string) (authprivacy.PostResponse, error)
	ReadSearchAdminMetrics(context.Context, [32]byte) (authprivacy.PostResponse, error)
}

func isSearchAdminPath(path string) bool {
	return path == searchDebugPath || path == searchRolloutPath || path == searchMetricsPath
}

func (b *boundary) communitySearchAdmin(w http.ResponseWriter, r *http.Request, backend any) {
	admin, ok := backend.(SearchAdminBackend)
	if !ok {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if r.URL.RawPath != "" || r.URL.RawQuery != "" {
		b.postBad(w, errMalformed)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		b.postFail(w, 405, "MALFORMED_REQUEST", 0)
		return
	}
	if hasHeader(r.Header, "Authorization") {
		if _, err := singleHeader(r.Header, "Authorization"); err != nil {
			b.postBad(w, errMalformed)
			return
		}
	}
	bearer, err := sessionCapability(r.Header, "Bearer")
	if err != nil {
		if errors.Is(err, errMalformed) {
			b.postBad(w, err)
			return
		}
		b.postFail(w, 401, "AUTHENTICATION_FAILED", 0)
		return
	}
	if hasHeader(r.Header, "Idempotency-Key") {
		b.postBad(w, errMalformed)
		return
	}
	var response authprivacy.PostResponse
	switch r.URL.Path {
	case searchDebugPath:
		object, err := readRequestObject(r, 4096, []string{"keyword"}, []string{"channelId", "postId", "sort", "cursor", "limit", "recordHistory", "mode"})
		if err != nil {
			b.postBad(w, err)
			return
		}
		keyword, err := stringField(object, "keyword")
		if err != nil {
			b.postBad(w, errMalformed)
			return
		}
		keyword, err = posts.NormalizeSearchKeyword(keyword)
		if err != nil {
			b.postBad(w, errMalformed)
			return
		}
		query := posts.SearchQuery{Keyword: keyword, Limit: 20, Sort: posts.SearchRelevance}
		if _, present := object["channelId"]; present {
			query.ChannelID, err = stringField(object, "channelId")
			if err != nil || !postValidID(query.ChannelID) {
				b.postBad(w, errMalformed)
				return
			}
		}
		if _, present := object["postId"]; present {
			query.PostID, err = stringField(object, "postId")
			if err != nil || !postValidID(query.PostID) {
				b.postBad(w, errMalformed)
				return
			}
		}
		if _, present := object["sort"]; present {
			query.Sort, err = stringField(object, "sort")
			if err != nil || query.Sort != posts.SearchRelevance && query.Sort != posts.SearchLatest {
				b.postBad(w, errMalformed)
				return
			}
		}
		if _, present := object["limit"]; present {
			query.Limit, err = integerField(object, "limit", 1, 50)
			if err != nil {
				b.postBad(w, err)
				return
			}
		}
		mode := ""
		if _, present := object["mode"]; present {
			mode, err = stringField(object, "mode")
			if err != nil || (mode != "hybrid" && mode != "lexical") {
				b.postBad(w, errMalformed)
				return
			}
		}
		response, err = admin.DebugSearch(r.Context(), bearer, query, mode)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	case searchRolloutPath:
		object, err := readRequestObject(r, 4096, []string{"enabled", "rolloutPercent"}, []string{"accountIds"})
		if err != nil {
			b.postBad(w, err)
			return
		}
		enabled, ok := object["enabled"].(bool)
		if !ok {
			b.postBad(w, errMalformed)
			return
		}
		percent, err := integerField(object, "rolloutPercent", 0, 100)
		if err != nil {
			b.postBad(w, err)
			return
		}
		accounts := []string{}
		if raw, present := object["accountIds"]; present {
			list, ok := raw.([]any)
			if !ok || len(list) > 1000 {
				b.postBad(w, errMalformed)
				return
			}
			for _, item := range list {
				id, ok := item.(string)
				if !ok || !postValidID(id) {
					b.postBad(w, errMalformed)
					return
				}
				accounts = append(accounts, id)
			}
		}
		response, err = admin.SetSearchRuntimeAudited(r.Context(), bearer, enabled, percent, accounts)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	case searchMetricsPath:
		object, err := readRequestObject(r, 1024, nil, nil)
		if err != nil || len(object) != 0 {
			b.postBad(w, errMalformed)
			return
		}
		response, err = admin.ReadSearchAdminMetrics(r.Context(), bearer)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	}
	if !validPostTime(response.ExpiresAt) || !validPostTime(response.ServerTime) || !response.ExpiresAt.After(response.ServerTime) {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	encoded, err := json.Marshal(response.Value)
	if err != nil {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	w.Header().Set("Session-Expires-At", utc(response.ExpiresAt))
	w.Header().Set("Server-Time", utc(response.ServerTime))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	_, _ = w.Write(append(encoded, '\n'))
}

var _ = time.Now
