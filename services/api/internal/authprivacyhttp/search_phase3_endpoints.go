package authprivacyhttp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

const (
	postSearchSuggestPath = "/api/v1/post-search/suggest"
	userSearchPath        = "/api/v1/user-search"
	commentSearchPath     = "/api/v1/comment-search"
	searchInsightsPath    = "/api/v1/moderation/search-insights"

	postSearchSuggestRoute authprivacy.PostReadKind = "postSearchSuggest"
	userSearchRoute        authprivacy.PostReadKind = "userSearch"
	commentSearchRoute     authprivacy.PostReadKind = "commentSearch"
)

type postSearchSuggestBackend interface {
	SuggestPostSearches(context.Context, [32]byte, posts.PostSearchSuggestionInput) (authprivacy.PostResponse, error)
}

type userSearchBackend interface {
	SearchUsers(context.Context, [32]byte, posts.UserSearchInput) (authprivacy.PostResponse, error)
}

type commentSearchBackend interface {
	SearchComments(context.Context, [32]byte, posts.CommentSearchInput) (authprivacy.PostResponse, error)
}

type searchInsightsBackend interface {
	ManageSearchInsights(context.Context, [32]byte, authprivacy.SearchInsightsInput) (authprivacy.PostResponse, error)
}

func (b *boundary) communityPostSearchSuggest(w http.ResponseWriter, r *http.Request, backend PostBackend, bearer [32]byte, route postRoute) {
	suggest, ok := backend.(postSearchSuggestBackend)
	if !ok {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	input, err := readPostSearchSuggest(r)
	if err != nil {
		b.postBad(w, err)
		return
	}
	route.limit = input.Limit
	response, err := suggest.SuggestPostSearches(r.Context(), bearer, input)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	b.writePostResponse(w, response, route, false)
}

func (b *boundary) communityUserSearch(w http.ResponseWriter, r *http.Request, backend PostBackend, bearer [32]byte, route postRoute) {
	search, ok := backend.(userSearchBackend)
	if !ok {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	input, err := readUserSearch(r)
	if err != nil {
		b.postBad(w, err)
		return
	}
	route.limit = input.Limit
	response, err := search.SearchUsers(r.Context(), bearer, input)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	b.writePostResponse(w, response, route, false)
}

func (b *boundary) communityCommentSearch(w http.ResponseWriter, r *http.Request, backend PostBackend, bearer [32]byte, route postRoute) {
	search, ok := backend.(commentSearchBackend)
	if !ok {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	input, err := readCommentSearch(r)
	if err != nil {
		b.postBad(w, err)
		return
	}
	route.limit = input.Limit
	response, err := search.SearchComments(r.Context(), bearer, input)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	b.writePostResponse(w, response, route, false)
}

func readPostSearchSuggest(r *http.Request) (posts.PostSearchSuggestionInput, error) {
	input := posts.PostSearchSuggestionInput{Limit: 10}
	object, err := readRequestObject(r, 2048, nil, []string{"prefix", "limit"})
	if err != nil {
		return input, err
	}
	if _, present := object["prefix"]; present {
		prefix, err := stringField(object, "prefix")
		if err != nil || utf8.RuneCountInString(prefix) > 50 || strings.ContainsFunc(prefix, unicode.IsControl) {
			return input, errMalformed
		}
		input.Prefix = prefix
	}
	if _, present := object["limit"]; present {
		limit, err := integerField(object, "limit", 1, 20)
		if err != nil {
			return input, errMalformed
		}
		input.Limit = limit
	}
	return input, nil
}

func readUserSearch(r *http.Request) (posts.UserSearchInput, error) {
	input := posts.UserSearchInput{Limit: 20}
	object, err := readRequestObject(r, 4096, []string{"keyword"}, []string{"cursor", "limit"})
	if err != nil {
		return input, err
	}
	keyword, err := stringField(object, "keyword")
	if err != nil {
		return input, errMalformed
	}
	input.Keyword, err = posts.NormalizeSearchKeyword(keyword)
	if err != nil {
		return input, errMalformed
	}
	if _, present := object["cursor"]; present {
		input.Cursor, err = stringField(object, "cursor")
		if err != nil || !validPostCursor(input.Cursor) {
			return input, posts.ErrCursorInvalid
		}
	}
	if _, present := object["limit"]; present {
		input.Limit, err = integerField(object, "limit", 1, 50)
		if err != nil {
			return input, errMalformed
		}
	}
	return input, nil
}

func readCommentSearch(r *http.Request) (posts.CommentSearchInput, error) {
	input := posts.CommentSearchInput{Limit: 20, Sort: posts.SearchRelevance}
	object, err := readRequestObject(r, 4096, []string{"keyword"}, []string{"channelId", "postId", "sort", "cursor", "limit", "filters"})
	if err != nil {
		return input, err
	}
	keyword, err := stringField(object, "keyword")
	if err != nil {
		return input, errMalformed
	}
	input.Keyword, err = posts.NormalizeSearchKeyword(keyword)
	if err != nil {
		return input, errMalformed
	}
	if _, present := object["channelId"]; present {
		id, err := stringField(object, "channelId")
		if err != nil || !postValidID(id) {
			return input, errMalformed
		}
		input.ChannelID = id
	}
	if _, present := object["postId"]; present {
		id, err := stringField(object, "postId")
		if err != nil || !postValidID(id) {
			return input, errMalformed
		}
		input.PostID = id
	}
	if _, present := object["sort"]; present {
		sort, err := stringField(object, "sort")
		if err != nil || sort != posts.SearchRelevance && sort != posts.SearchLatest {
			return input, errMalformed
		}
		input.Sort = sort
	}
	if _, present := object["cursor"]; present {
		input.Cursor, err = stringField(object, "cursor")
		if err != nil || !validPostCursor(input.Cursor) {
			return input, posts.ErrCursorInvalid
		}
	}
	if _, present := object["limit"]; present {
		input.Limit, err = integerField(object, "limit", 1, 50)
		if err != nil {
			return input, errMalformed
		}
	}
	if raw, present := object["filters"]; present {
		filters, ferr := parseSearchFiltersField(raw)
		if ferr != nil {
			return input, ferr
		}
		normalized, nerr := filters.Normalize()
		if nerr != nil {
			return input, errMalformed
		}
		input.Filters = normalized
	}
	return input, nil
}

func (b *boundary) communitySearchInsights(w http.ResponseWriter, r *http.Request, backend any) {
	insights, ok := backend.(searchInsightsBackend)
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
	if hasHeader(r.Header, "Idempotency-Key") {
		b.postBad(w, errMalformed)
		return
	}
	bearer, err := sessionCapability(r.Header, "Bearer")
	if err != nil {
		if err == errMalformed {
			b.postBad(w, err)
			return
		}
		b.postFail(w, 401, "AUTHENTICATION_FAILED", 0)
		return
	}
	input, err := readSearchInsightsInput(r)
	if err != nil {
		b.postBad(w, err)
		return
	}
	response, err := insights.ManageSearchInsights(r.Context(), bearer, input)
	if err != nil {
		b.postFailure(w, err)
		return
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
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(encoded, '\n'))
}

func readSearchInsightsInput(r *http.Request) (authprivacy.SearchInsightsInput, error) {
	var input authprivacy.SearchInsightsInput
	object, err := readRequestObject(r, 8192, []string{"action"}, []string{
		"windowDays", "status", "querySha256", "decision", "note", "limit", "minCount",
		"entryId", "standard", "aliases", "pinyin", "initials", "courseCode", "category", "description",
	})
	if err != nil {
		return input, err
	}
	input.Action, err = stringField(object, "action")
	if err != nil || (input.Action != "dashboard" && input.Action != "candidates" && input.Action != "review" && input.Action != "promote" && input.Action != "export_eval") {
		return input, errMalformed
	}
	if _, present := object["windowDays"]; present {
		input.WindowDays, err = integerField(object, "windowDays", 1, 90)
		if err != nil {
			return input, errMalformed
		}
	} else {
		input.WindowDays = 30
	}
	if _, present := object["limit"]; present {
		input.Limit, err = integerField(object, "limit", 1, 100)
		if err != nil {
			return input, errMalformed
		}
	} else {
		input.Limit = 50
	}
	if _, present := object["minCount"]; present {
		input.MinCount, err = integerField(object, "minCount", 1, 100000)
		if err != nil {
			return input, errMalformed
		}
	} else {
		input.MinCount = 1
	}
	for _, field := range []struct {
		name string
		max  int
		dst  *string
	}{{"status", 16, &input.Status}, {"querySha256", 64, &input.QuerySha256}, {"decision", 16, &input.Decision}, {"note", 512, &input.Note},
		{"entryId", 64, &input.EntryID}, {"standard", 128, &input.Standard}, {"courseCode", 32, &input.CourseCode}, {"category", 64, &input.Category}, {"description", 512, &input.Description}} {
		if _, present := object[field.name]; !present {
			continue
		}
		value, err := stringField(object, field.name)
		if err != nil || len(value) > field.max*4 {
			return input, errMalformed
		}
		*field.dst = value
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
			if !ok || len(v) > 512 {
				return input, errMalformed
			}
			out = append(out, v)
		}
		*field.dst = out
	}
	return input, nil
}

func strictCommentSearchPage(value any, route postRoute) (posts.CommentSearchPage, error) {
	result, ok := value.(posts.CommentSearchPage)
	if p, yes := value.(*posts.CommentSearchPage); yes && p != nil {
		result, ok = *p, true
	}
	if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
		return posts.CommentSearchPage{}, errMalformed
	}
	if len(result.Items) == 0 && result.NextCursor != nil {
		return posts.CommentSearchPage{}, errMalformed
	}
	for _, item := range result.Items {
		if !postValidID(item.CommentID) || !postValidID(item.PostID) || item.RootCommentID != "" && !postValidID(item.RootCommentID) ||
			!postValidID(item.PostChannelID) || !validPostTime(item.PublishedAt) || !validPublicAuthor(item.Author) ||
			item.HitSource != "comment" || len([]rune(item.Snippet)) > 512 || !utf8.ValidString(item.Snippet) || strings.ContainsFunc(item.Snippet, func(r rune) bool {
			return r == 0 || (r < 0x20 && r != '\t' && r != '\n') || r == 0x7f
		}) {
			return posts.CommentSearchPage{}, errMalformed
		}
	}
	return result, nil
}

func readSearchOCRInput(r *http.Request) (authprivacy.SearchOCRInput, error) {
	var input authprivacy.SearchOCRInput
	object, err := readRequestObject(r, 16384, []string{"action"}, []string{"postId", "contentVersionId", "text", "ocrVersion"})
	if err != nil {
		return input, err
	}
	input.Action, err = stringField(object, "action")
	if err != nil || (input.Action != "status" && input.Action != "list" && input.Action != "correct" && input.Action != "reprocess") {
		return input, errMalformed
	}
	if _, present := object["postId"]; present {
		input.PostID, err = stringField(object, "postId")
		if err != nil || !postValidID(input.PostID) {
			return input, errMalformed
		}
	}
	if _, present := object["contentVersionId"]; present {
		input.ContentVersionID, err = stringField(object, "contentVersionId")
		if err != nil || !postValidID(input.ContentVersionID) {
			return input, errMalformed
		}
	}
	if _, present := object["text"]; present {
		input.Text, err = stringField(object, "text")
		if err != nil || !utf8.ValidString(input.Text) || utf8.RuneCountInString(input.Text) > 10000 {
			return input, errMalformed
		}
	}
	if _, present := object["ocrVersion"]; present {
		input.OCRVersion, err = stringField(object, "ocrVersion")
		if err != nil || len(input.OCRVersion) > 64 {
			return input, errMalformed
		}
	}
	return input, nil
}

func readSearchIndexInput(r *http.Request) (authprivacy.SearchIndexInput, error) {
	var input authprivacy.SearchIndexInput
	object, err := readRequestObject(r, 4<<20, []string{"action"}, []string{
		"version", "embeddingModel", "dimension", "formatVersion", "maxCodePoints", "description",
		"reason", "batchSize", "afterPostId", "limit", "items",
	})
	if err != nil {
		return input, err
	}
	input.Action, err = stringField(object, "action")
	if err != nil || (input.Action != "status" && input.Action != "register" && input.Action != "backfill" &&
		input.Action != "evaluate" && input.Action != "switch" && input.Action != "rollback" &&
		input.Action != "cleanup" && input.Action != "export" && input.Action != "import") {
		return input, errMalformed
	}
	for _, field := range []struct {
		name string
		max  int
		dst  *string
	}{{"version", 64, &input.Version}, {"embeddingModel", 256, &input.EmbeddingModel}, {"formatVersion", 32, &input.FormatVersion},
		{"description", 512, &input.Description}, {"reason", 512, &input.Reason}, {"afterPostId", 64, &input.AfterPostID}} {
		if _, present := object[field.name]; !present {
			continue
		}
		value, err := stringField(object, field.name)
		if err != nil || len(value) > field.max {
			return input, errMalformed
		}
		*field.dst = value
	}
	for _, field := range []struct {
		name string
		min  int
		max  int
		dst  *int
	}{{"dimension", 0, 8192, &input.Dimension}, {"maxCodePoints", 0, 100000, &input.MaxCodePoints},
		{"batchSize", 0, 10000, &input.BatchSize}, {"limit", 0, 100, &input.Limit}} {
		if _, present := object[field.name]; !present {
			continue
		}
		value, err := integerField(object, field.name, field.min, field.max)
		if err != nil {
			return input, errMalformed
		}
		*field.dst = value
	}
	if raw, present := object["items"]; present {
		list, ok := raw.([]any)
		if !ok || len(list) > 100 {
			return input, errMalformed
		}
		input.Items = make([]authprivacy.SearchIndexImportItem, 0, len(list))
		for _, rawItem := range list {
			itemObj, ok := rawItem.(map[string]any)
			if !ok {
				return input, errMalformed
			}
			for key := range itemObj {
				switch key {
				case "postId", "contentHash", "embeddingModel", "dimension", "formatVersion", "embedding", "embeddingI8", "embeddingI16", "signBits":
				default:
					return input, errMalformed
				}
			}
			var item authprivacy.SearchIndexImportItem
			for _, field := range []struct {
				name string
				max  int
				dst  *string
			}{{"postId", 64, &item.PostID}, {"contentHash", 64, &item.ContentHash}, {"embeddingModel", 256, &item.EmbeddingModel},
				{"formatVersion", 32, &item.FormatVersion}, {"embedding", 1 << 20, &item.Embedding},
				{"embeddingI8", 1 << 20, &item.EmbeddingI8}, {"embeddingI16", 1 << 20, &item.EmbeddingI16}, {"signBits", 4096, &item.SignBits}} {
				if _, present := itemObj[field.name]; !present {
					return input, errMalformed
				}
				value, err := stringField(itemObj, field.name)
				if err != nil || len(value) > field.max {
					return input, errMalformed
				}
				*field.dst = value
			}
			if _, present := itemObj["dimension"]; !present {
				return input, errMalformed
			}
			dim, err := integerField(itemObj, "dimension", 1, 8192)
			if err != nil {
				return input, errMalformed
			}
			item.Dimension = dim
			input.Items = append(input.Items, item)
		}
	}
	return input, nil
}
