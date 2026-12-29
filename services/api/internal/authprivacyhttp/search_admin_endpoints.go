package authprivacyhttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

const (
	searchDebugPath      = "/api/v1/moderation/search-debug"
	searchRolloutPath    = "/api/v1/moderation/search-rollout"
	searchMetricsPath    = "/api/v1/moderation/search-metrics"
	searchDictionaryPath = "/api/v1/moderation/search-dictionary"
	searchExperimentPath = "/api/v1/moderation/search-experiment"
	searchOCRPath        = "/api/v1/moderation/search-ocr"
	searchIndexPath      = "/api/v1/moderation/search-index"
)

type SearchAdminBackend interface {
	DebugSearch(context.Context, [32]byte, posts.SearchQuery, string) (authprivacy.PostResponse, error)
	SetSearchRuntimeAudited(context.Context, [32]byte, bool, int, []string) (authprivacy.PostResponse, error)
	ReadSearchAdminMetrics(context.Context, [32]byte) (authprivacy.PostResponse, error)
}

type searchAdminPhase2Backend interface {
	ManageSearchDictionary(context.Context, [32]byte, authprivacy.SearchDictionaryInput) (authprivacy.PostResponse, error)
	SetSearchExperimentAudited(context.Context, [32]byte, bool, int, []string, string) (authprivacy.PostResponse, error)
}

type searchAdminOCRBackend interface {
	ManageSearchOCR(context.Context, [32]byte, authprivacy.SearchOCRInput) (authprivacy.PostResponse, error)
}

type searchAdminIndexBackend interface {
	ManageSearchIndex(context.Context, [32]byte, authprivacy.SearchIndexInput) (authprivacy.PostResponse, error)
}

func isSearchAdminPath(path string) bool {
	return path == searchDebugPath || path == searchRolloutPath || path == searchMetricsPath || path == searchDictionaryPath || path == searchExperimentPath || path == searchInsightsPath || path == searchOCRPath || path == searchIndexPath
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
		object, err := readRequestObject(r, 4096, []string{"keyword"}, []string{"channelId", "postId", "sort", "cursor", "limit", "recordHistory", "mode", "filters", "exportReport"})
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
		if raw, present := object["filters"]; present {
			filters, ferr := parseSearchFiltersField(raw)
			if ferr != nil {
				b.postBad(w, errMalformed)
				return
			}
			normalized, nerr := filters.Normalize()
			if nerr != nil {
				b.postBad(w, errMalformed)
				return
			}
			query.Filters = normalized
		}
		if raw, present := object["exportReport"]; present {
			export, ok := raw.(bool)
			if !ok {
				b.postBad(w, errMalformed)
				return
			}
			query.DebugExport = export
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
	case searchDictionaryPath:
		phase2, ok := backend.(searchAdminPhase2Backend)
		if !ok {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		input, parseErr := readSearchDictionaryInput(r)
		if parseErr != nil {
			b.postBad(w, parseErr)
			return
		}
		response, err = phase2.ManageSearchDictionary(r.Context(), bearer, input)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	case searchExperimentPath:
		phase2, ok := backend.(searchAdminPhase2Backend)
		if !ok {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		enabled, percent, accounts, name, parseErr := readSearchExperimentInput(r)
		if parseErr != nil {
			b.postBad(w, parseErr)
			return
		}
		response, err = phase2.SetSearchExperimentAudited(r.Context(), bearer, enabled, percent, accounts, name)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	case searchInsightsPath:
		b.communitySearchInsights(w, r, backend)
		return
	case searchOCRPath:
		ocr, ok := backend.(searchAdminOCRBackend)
		if !ok {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		input, parseErr := readSearchOCRInput(r)
		if parseErr != nil {
			b.postBad(w, parseErr)
			return
		}
		response, err = ocr.ManageSearchOCR(r.Context(), bearer, input)
		if err != nil {
			b.postFailure(w, err)
			return
		}
	case searchIndexPath:
		index, ok := backend.(searchAdminIndexBackend)
		if !ok {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		input, parseErr := readSearchIndexInput(r)
		if parseErr != nil {
			b.postBad(w, parseErr)
			return
		}
		response, err = index.ManageSearchIndex(r.Context(), bearer, input)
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

func readSearchDictionaryInput(r *http.Request) (authprivacy.SearchDictionaryInput, error) {
	var input authprivacy.SearchDictionaryInput
	object, err := readRequestObject(r, 8192, []string{"action"}, []string{
		"entryId", "standard", "aliases", "pinyin", "initials", "courseCode", "category", "enabled", "description",
	})
	if err != nil {
		return input, err
	}
	input.Action, err = stringField(object, "action")
	if err != nil || (input.Action != "list" && input.Action != "upsert" && input.Action != "publish" && input.Action != "candidates") {
		return input, errMalformed
	}
	if _, present := object["entryId"]; present {
		input.EntryID, err = stringField(object, "entryId")
		if err != nil || len(input.EntryID) > 64 {
			return input, errMalformed
		}
	}
	if _, present := object["standard"]; present {
		input.Standard, err = stringField(object, "standard")
		if err != nil || len([]rune(input.Standard)) > 128 {
			return input, errMalformed
		}
	}
	for _, field := range []struct {
		name string
		dst  *[]string
	}{{"aliases", &input.Aliases}, {"pinyin", &input.Pinyin}, {"initials", &input.Initials}} {
		raw, present := object[field.name]
		if !present {
			continue
		}
		list, ok := raw.([]any)
		if !ok || len(list) > 64 {
			return input, errMalformed
		}
		out := make([]string, 0, len(list))
		for _, item := range list {
			v, ok := item.(string)
			if !ok || len(v) > 128 {
				return input, errMalformed
			}
			out = append(out, v)
		}
		*field.dst = out
	}
	if _, present := object["courseCode"]; present {
		input.CourseCode, err = stringField(object, "courseCode")
		if err != nil || len(input.CourseCode) > 32 {
			return input, errMalformed
		}
	}
	if _, present := object["category"]; present {
		input.Category, err = stringField(object, "category")
		if err != nil || len(input.Category) > 64 {
			return input, errMalformed
		}
	}
	if _, present := object["enabled"]; present {
		v, ok := object["enabled"].(bool)
		if !ok {
			return input, errMalformed
		}
		input.Enabled = &v
	}
	if _, present := object["description"]; present {
		input.Description, err = stringField(object, "description")
		if err != nil || len(input.Description) > 512 {
			return input, errMalformed
		}
	}
	if input.Action == "upsert" {
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`).MatchString(input.EntryID) || strings.TrimSpace(input.Standard) == "" {
			return input, errMalformed
		}
		for _, p := range input.Pinyin {
			if !regexp.MustCompile(`^[a-z0-9]+$`).MatchString(p) || len(p) > 32 {
				return input, errMalformed
			}
		}
		for _, p := range input.Initials {
			if !regexp.MustCompile(`^[a-z0-9]+$`).MatchString(p) || len(p) < 2 || len(p) > 32 {
				return input, errMalformed
			}
		}
	}
	return input, nil
}

func readSearchExperimentInput(r *http.Request) (bool, int, []string, string, error) {
	object, err := readRequestObject(r, 4096, []string{"enabled", "treatmentPercent"}, []string{"accountIds", "name"})
	if err != nil {
		return false, 0, nil, "", err
	}
	enabled, ok := object["enabled"].(bool)
	if !ok {
		return false, 0, nil, "", errMalformed
	}
	percent, err := integerField(object, "treatmentPercent", 0, 100)
	if err != nil {
		return false, 0, nil, "", errMalformed
	}
	accounts := []string{}
	if raw, present := object["accountIds"]; present {
		list, ok := raw.([]any)
		if !ok || len(list) > 1000 {
			return false, 0, nil, "", errMalformed
		}
		for _, item := range list {
			id, ok := item.(string)
			if !ok || !postValidID(id) {
				return false, 0, nil, "", errMalformed
			}
			accounts = append(accounts, id)
		}
	}
	name := ""
	if _, present := object["name"]; present {
		name, err = stringField(object, "name")
		if err != nil || len(name) > 64 {
			return false, 0, nil, "", errMalformed
		}
	}
	return enabled, percent, accounts, name, nil
}
