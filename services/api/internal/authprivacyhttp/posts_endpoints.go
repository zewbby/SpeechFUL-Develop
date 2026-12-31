package authprivacyhttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

// PostBackend 的所有方法须由同一最终 C Gate 事务完成；HTTP 不代替授权。
type PostBackend interface {
	ExecutePostCommand(context.Context, [32]byte, string, posts.Intent) (authprivacy.PostResponse, error)
	GetPostCommand(context.Context, [32]byte, string) (authprivacy.PostResponse, error)
	SealPostCommand(context.Context, [32]byte, string, posts.SealInput) (authprivacy.PostResponse, error)
	ReadPosts(context.Context, [32]byte, authprivacy.PostQuery) (authprivacy.PostResponse, error)
}

type FeedPreferenceBackend interface {
	ReplaceFeedPreferences(context.Context, [32]byte, posts.FeedPreferences) (authprivacy.PostResponse, error)
}

type postRoute struct {
	includeTags        bool
	includeExplanation bool
	includeSuggestion  bool
	includeReasons     bool
	includeFacets      bool
	edit               string
	editCommand        string
	editImage          string
	editCapabilities   bool
	repostIdentity     string
	block              string
	kind               authprivacy.PostReadKind
	id                 string
	operation          posts.Operation
	command            bool
	seal               bool
	methods            string
	preview            bool
	incremental        bool
	windowDirection    string
	windowPreviews     bool
	limit              int
	version            int32
	ids                []string
	enabled            *bool
}

func (route postRoute) allows(method string) bool {
	for _, allowed := range strings.Split(route.methods, ", ") {
		if method == allowed {
			return true
		}
	}
	return false
}

func isPostPath(path string) bool {
	if path == postLinkResolvePath || path == postTagPath || path == postTagSuggestionsPath || path == postSearchPath || path == postSearchFeedbackPath || path == postSearchHistoryPath || path == postSearchSuggestPath || path == userSearchPath || path == commentSearchPath || path == "/api/v1/me/reposts" {
		return true
	}
	for _, prefix := range []string{"/api/v1/post-commands", "/api/v1/me/post-tasks", "/api/v1/me/posts", "/api/v1/me/post-composer-context", "/api/v1/me/blocked-authors", "/api/v1/posts", "/api/v1/feed", "/api/v1/me/feed-preferences", "/api/v1/me/liked-posts", "/api/v1/me/favorite-posts"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return strings.HasPrefix(path, "/api/v1/channels/")
}

func parsePostRoute(path string) (postRoute, error) {
	switch path {
	case postTagPath:
		return postRoute{kind: postTagRoute, methods: "POST"}, nil
	case postTagSuggestionsPath:
		return postRoute{kind: postTagSuggestionsRoute, methods: "POST"}, nil
	case postLinkResolvePath:
		return postRoute{kind: postLinkResolveRoute, methods: "POST"}, nil
	case "/api/v1/feed/hot-posts":
		return postRoute{kind: hotPostsRoute, methods: "GET"}, nil
	case "/api/v1/feed/hot":
		return postRoute{kind: hotRankRoute, methods: "GET"}, nil
	case postSearchPath:
		return postRoute{kind: postSearchRoute, methods: "POST"}, nil
	case postSearchFeedbackPath:
		return postRoute{kind: postSearchFeedbackRoute, methods: "POST"}, nil
	case postSearchHistoryPath:
		return postRoute{kind: postSearchHistoryRoute, methods: "GET, POST"}, nil
	case postSearchSuggestPath:
		return postRoute{kind: postSearchSuggestRoute, methods: "POST"}, nil
	case userSearchPath:
		return postRoute{kind: userSearchRoute, methods: "POST"}, nil
	case commentSearchPath:
		return postRoute{kind: commentSearchRoute, methods: "POST"}, nil
	}
	if path == "/api/v1/me/reposts" {
		return postRoute{kind: authprivacy.PostRepostList, methods: "GET"}, nil
	}
	if !strings.HasPrefix(path, "/api/v1/") {
		return postRoute{}, errMalformed
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/v1/"), "/")
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "share" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: postShareRoute, id: parts[1], methods: "GET"}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "author" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostAuthor, id: parts[1], methods: "GET"}, nil
	}
	if len(parts) == 4 && parts[0] == "posts" && parts[2] == "author" && parts[3] == "block" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{block: "set", id: parts[1], methods: "PUT"}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "hidden" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostHiddenState, id: parts[1], methods: "GET, PUT"}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "repost" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostRepostState, id: parts[1], methods: "GET, PUT"}, nil
	}
	if len(parts) == 2 && parts[0] == "feed" && parts[1] == "interactions" {
		return postRoute{kind: authprivacy.PostInteractionBatch, methods: "POST"}, nil
	}
	if len(parts) == 1 && parts[0] == "feed" {
		return postRoute{kind: authprivacy.PostFeed, methods: "GET"}, nil
	}
	if len(parts) == 2 && parts[0] == "post-commands" {
		if _, err := posts.ParseCommandKey(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{id: parts[1], command: true, methods: "GET, PUT"}, nil
	}
	if len(parts) == 3 && parts[0] == "post-commands" && parts[2] == "seal" {
		if _, err := posts.ParseCommandKey(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{id: parts[1], seal: true, methods: "POST"}, nil
	}
	if len(parts) == 2 && parts[0] == "me" {
		switch parts[1] {
		case "feed-preferences":
			return postRoute{kind: authprivacy.PostFeedPreferences, methods: "GET, PUT"}, nil
		case "post-composer-context":
			return postRoute{kind: authprivacy.PostComposerContext, methods: "GET"}, nil
		case "post-tasks":
			return postRoute{kind: authprivacy.PostTaskList, methods: "GET"}, nil
		case "liked-posts":
			return postRoute{kind: authprivacy.PostLikedList, methods: "GET"}, nil
		case "favorite-posts":
			return postRoute{kind: authprivacy.PostFavoriteList, methods: "GET"}, nil
		case "blocked-authors":
			return postRoute{block: "list", methods: "GET"}, nil
		case "posts":
			return postRoute{kind: authprivacy.PostOwnList, methods: "GET"}, nil
		}
	}
	if len(parts) == 3 && parts[0] == "me" && parts[1] == "blocked-authors" {
		if _, err := posts.ParseResourceID(parts[2]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{block: "remove", id: parts[2], methods: "DELETE"}, nil
	}
	if len(parts) == 3 && parts[0] == "me" && parts[1] == "post-tasks" {
		if _, err := posts.ParseResourceID(parts[2]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostTaskDetail, id: parts[2], methods: "GET"}, nil
	}
	if len(parts) == 4 && parts[0] == "me" && parts[1] == "post-tasks" {
		if _, err := posts.ParseResourceID(parts[2]); err != nil {
			return postRoute{}, errMalformed
		}
		operation := map[string]posts.Operation{"cancel": posts.Cancel, "retry": posts.Retry, "hide": posts.HideTask}[parts[3]]
		if !operation.Valid() {
			return postRoute{}, errMalformed
		}
		return postRoute{operation: operation, id: parts[2], methods: "POST"}, nil
	}
	if len(parts) == 4 && parts[0] == "me" && parts[1] == "posts" && parts[3] == "capabilities" {
		if _, err := posts.ParseResourceID(parts[2]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostCapabilities, id: parts[2], methods: "GET"}, nil
	}
	if len(parts) >= 4 && parts[0] == "me" && parts[1] == "posts" {
		return parsePostEditRoute(parts)
	}
	if len(parts) == 3 && parts[0] == "channels" && parts[2] == "posts" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostChannelFeed, id: parts[1], methods: "GET"}, nil
	}
	if len(parts) == 2 && parts[0] == "posts" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostDetail, id: parts[1], methods: "GET"}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && (parts[2] == "interactions" || parts[2] == "like" || parts[2] == "favorite") {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		kind, method := authprivacy.PostInteractions, "GET"
		if parts[2] == "like" {
			kind, method = authprivacy.PostLikeSet, "PUT"
		} else if parts[2] == "favorite" {
			kind, method = authprivacy.PostFavoriteSet, "PUT"
		}
		return postRoute{kind: kind, id: parts[1], methods: method}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "views" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{kind: authprivacy.PostViewRecord, id: parts[1], methods: "POST"}, nil
	}
	if len(parts) == 3 && parts[0] == "posts" && parts[2] == "delete" {
		if _, err := posts.ParseResourceID(parts[1]); err != nil {
			return postRoute{}, errMalformed
		}
		return postRoute{operation: posts.DeletePost, id: parts[1], methods: "POST"}, nil
	}
	return postRoute{}, errMalformed
}

func postListKind(kind authprivacy.PostReadKind) bool {
	if kind == authprivacy.PostRepostList {
		return true
	}
	return kind == authprivacy.PostTaskList || kind == authprivacy.PostChannelFeed || kind == authprivacy.PostOwnList || kind == authprivacy.PostLikedList || kind == authprivacy.PostFavoriteList || kind == authprivacy.PostFeed || kind == authprivacy.PostAuthor
}

func allowsPostListQuery(r *http.Request) bool {
	route, err := parsePostRoute(r.URL.Path)
	return err == nil && r.Method == http.MethodGet && (postListKind(route.kind) || route.kind == postSearchHistoryRoute)
}

func (b *boundary) communityPostsPublic(w http.ResponseWriter, r *http.Request, backend PostBackend) {
	if isPostImagePath(r.URL.Path) {
		images, _ := backend.(PostImageBackend)
		b.communityPostImages(w, r, images)
		return
	}
	route, err := parsePostRoute(r.URL.Path)
	if err != nil || r.URL.RawPath != "" {
		b.postBad(w, errMalformed)
		return
	}
	if route.kind == postSearchRoute {
		// Search responses always carry X-Search-Mode, including auth and
		// validation failures before the backend is reached.
		w.Header().Set("X-Search-Mode", "lexical_only")
	}
	if values := r.Header.Values("X-Post-Tags"); len(values) > 1 || len(values) == 1 && values[0] != "v1" {
		b.postBad(w, errMalformed)
		return
	}
	if values := r.Header.Values("X-Search-Explanation"); len(values) > 1 || len(values) == 1 && values[0] != "v1" {
		b.postBad(w, errMalformed)
		return
	}
	if route.kind == postSearchRoute {
		if values := r.Header.Values("X-Search-Suggestion"); len(values) > 1 || len(values) == 1 && values[0] != "v1" {
			b.postBad(w, errMalformed)
			return
		}
		route.includeSuggestion = r.Header.Get("X-Search-Suggestion") == "v1"
	}
	if values := r.Header.Values("X-Search-Reasons"); len(values) > 1 || len(values) == 1 && values[0] != "v1" {
		b.postBad(w, errMalformed)
		return
	}
	if route.kind == postSearchRoute {
		route.includeReasons = r.Header.Get("X-Search-Reasons") == "v1"
	}
	route.includeTags = r.Header.Get("X-Post-Tags") == "v1" || route.kind == postTagRoute || route.kind == postTagSuggestionsRoute
	route.includeExplanation = r.Header.Get("X-Search-Explanation") == "v1" || route.includeReasons
	if !route.allows(r.Method) {
		w.Header().Set("Allow", route.methods)
		b.postFail(w, 405, "MALFORMED_REQUEST", 0)
		return
	}
	for _, header := range []string{"V-Installation-ID", "OTP-Flow-ID", "Reset-Intent-ID", "Credential-Change-ID", "Content-Encoding"} {
		if hasHeader(r.Header, header) {
			b.postBad(w, errMalformed)
			return
		}
	}
	legacy, err := channelCatalogMode(r.Header)
	if err != nil {
		b.postBad(w, err)
		return
	}
	if legacy {
		r = r.WithContext(channels.WithLegacyCatalog(r.Context()))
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
	if route.edit != "" {
		edit, _ := backend.(PostEditBackend)
		b.communityPostEdit(w, r, edit, bearer, route)
		return
	}
	if hasHeader(r.Header, "X-Post-Edit") {
		version, err := singleHeader(r.Header, "X-Post-Edit")
		if err != nil || route.kind != authprivacy.PostCapabilities || version != "v1" {
			b.postBad(w, errMalformed)
			return
		}
		route.editCapabilities = true
	}
	command := ""
	if route.block != "" || route.command || route.seal || r.Method == http.MethodGet || route.kind == postLinkResolveRoute || isPostSearchKind(route.kind) || route.kind == authprivacy.PostViewRecord || route.kind == authprivacy.PostFeedPreferences || isPostInteractionKind(route.kind) || isRepostKind(route.kind) || isHiddenPostKind(route.kind) {
		if hasHeader(r.Header, "Idempotency-Key") {
			b.postBad(w, errMalformed)
			return
		}
	} else {
		command, err = singleHeader(r.Header, "Idempotency-Key")
		if err != nil {
			b.postBad(w, errMalformed)
			return
		}
		if _, err = posts.ParseCommandKey(command); err != nil {
			b.postBad(w, errMalformed)
			return
		}
	}
	if backend == nil {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if route.block != "" {
		b.communityAuthorBlocks(w, r, backend, bearer, route)
		return
	}
	if route.kind == postTagRoute || route.kind == postTagSuggestionsRoute {
		b.communityPostTags(w, r, backend, bearer, route)
		return
	}
	if route.kind == postShareRoute || route.kind == postLinkResolveRoute {
		b.communityPostSharing(w, r, backend, bearer, route)
		return
	}
	if isPostSearchKind(route.kind) {
		b.communityPostSearch(w, r, backend, bearer, route)
		return
	}
	if route.kind == hotPostsRoute {
		b.communityRankings(w, r, backend, bearer, route)
		return
	}
	if route.kind == hotRankRoute {
		b.communityHotRank(w, r, backend, bearer)
		return
	}
	if isHiddenPostKind(route.kind) {
		if r.Method == http.MethodPut {
			route.kind = authprivacy.PostHiddenSet
		}
		b.communityHiddenPost(w, r, backend, bearer, route)
		return
	}
	if isRepostKind(route.kind) {
		if r.Method == http.MethodPut {
			route.kind = authprivacy.PostRepostSet
		}
		b.communityPostReposts(w, r, backend, bearer, route)
		return
	}
	if isPostInteractionKind(route.kind) {
		b.communityPostInteractions(w, r, backend, bearer, route)
		return
	}
	if r.Method == http.MethodGet {
		query, err := postReadQuery(r, route)
		if err != nil {
			b.postBad(w, err)
			return
		}
		route.limit = query.Limit
		route.incremental = query.Incremental
		if query.Incremental {
			route.windowDirection = "initial"
			if query.Cursor != "" {
				route.windowDirection = "older"
			}
			if query.RefreshCursor != "" {
				route.windowDirection = "newer"
			}
		}
		if route.kind == authprivacy.PostFeed || route.kind == authprivacy.PostAuthor {
			var previewErr error
			route.preview, previewErr = postPreviewRequested(r)
			if previewErr != nil {
				b.postBad(w, previewErr)
				return
			}
			query.ImageSizes = route.preview
			route.id = query.ID
		}
		if hasHeader(r.Header, "X-Feed-Initial-Extras") {
			extras, e := singleHeader(r.Header, "X-Feed-Initial-Extras")
			if e != nil || extras != "previews-v1" || route.kind != authprivacy.PostFeed || !route.preview || route.windowDirection != "initial" || query.ID != "" {
				b.postBad(w, errMalformed)
				return
			}
			query.WindowPreviews, route.windowPreviews = true, true
		}
		if hasHeader(r.Header, "X-Feed-Continuation-Extras") {
			extras, e := singleHeader(r.Header, "X-Feed-Continuation-Extras")
			if e != nil || extras != "previews-v1" || route.kind != authprivacy.PostFeed || !route.preview || route.windowDirection != "older" {
				b.postBad(w, errMalformed)
				return
			}
			query.WindowPreviews, route.windowPreviews = true, true
		}

		var response authprivacy.PostResponse
		if route.command {
			response, err = backend.GetPostCommand(r.Context(), bearer, route.id)
		} else {
			response, err = backend.ReadPosts(r.Context(), bearer, query)
		}
		if err != nil {
			b.postFailure(w, err)
			return
		}
		b.writePostResponse(w, response, route, false)
		return
	}
	if route.kind == authprivacy.PostViewRecord {
		if noBodyOrQuery(r) != nil {
			b.postBad(w, errMalformed)
			return
		}
		response, err := backend.ReadPosts(r.Context(), bearer, authprivacy.PostQuery{Kind: route.kind, ID: route.id})
		if err != nil {
			b.postFailure(w, err)
			return
		}
		b.writePostResponse(w, response, route, false)
		return
	}
	if route.kind == authprivacy.PostFeedPreferences {
		input, err := feedPreferencesInput(r)
		if err != nil {
			b.postBad(w, err)
			return
		}
		preferences, ok := backend.(FeedPreferenceBackend)
		if !ok {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		response, err := preferences.ReplaceFeedPreferences(r.Context(), bearer, input)
		if err != nil {
			b.postFailure(w, err)
			return
		}
		b.writePostResponse(w, response, route, false)
		return
	}
	if route.seal {
		object, err := readRequestObject(r, 1024, []string{"operation", "requestDigest"}, nil)
		if err != nil {
			b.postBad(w, err)
			return
		}
		operation, e1 := stringField(object, "operation")
		digest, e2 := stringField(object, "requestDigest")
		input := posts.SealInput{Operation: posts.Operation(operation), RequestDigest: digest}
		if e1 != nil || e2 != nil || !input.Operation.Valid() {
			b.postBad(w, errMalformed)
			return
		}
		if _, err := posts.ParseRequestDigest(input.RequestDigest); err != nil {
			b.postBad(w, errMalformed)
			return
		}
		route.operation = input.Operation
		response, err := backend.SealPostCommand(r.Context(), bearer, route.id, input)
		if err != nil {
			b.postFailure(w, err)
			return
		}
		b.writePostResponse(w, response, route, false)
		return
	}
	intent, err := postIntent(r, route)
	if err != nil {
		b.postBad(w, err)
		return
	}
	if route.command {
		command = route.id
		route.operation = posts.Create
	}
	route.version = intent.ExpectedAttemptVersion
	response, err := backend.ExecutePostCommand(r.Context(), bearer, command, intent)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	b.writePostResponse(w, response, route, true)
}

func postReadQuery(r *http.Request, route postRoute) (authprivacy.PostQuery, error) {
	query := authprivacy.PostQuery{Kind: route.kind, ID: route.id, Limit: 20, EditCapabilities: route.editCapabilities}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(body) != 0 {
			return query, errMalformed
		}
	}
	if r.URL.ForceQuery {
		return query, errMalformed
	}
	if !postListKind(route.kind) {
		if r.URL.RawQuery != "" {
			return query, errMalformed
		}
		return query, nil
	}
	if r.URL.RawQuery == "" {
		return query, nil
	}
	for _, part := range strings.Split(r.URL.RawQuery, "&") {
		pair := strings.SplitN(part, "=", 2)
		if len(pair) != 2 || pair[0] == "" || pair[1] == "" {
			return query, errMalformed
		}
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return query, errMalformed
	}
	for name, items := range values {
		if len(items) != 1 {
			return query, errMalformed
		}
		switch name {
		case "paging":
			if route.kind != authprivacy.PostFeed || items[0] != "incremental-v1" {
				return query, errMalformed
			}
			query.Incremental = true
		case "refreshCursor":
			if route.kind != authprivacy.PostFeed || !validPostCursor(items[0]) {
				return query, errMalformed
			}
			query.RefreshCursor = items[0]
		case "identityId":
			if route.kind != authprivacy.PostOwnList || !postValidID(items[0]) {
				return query, errMalformed
			}
			query.IdentityID = items[0]
		case "channelId":
			if route.kind != authprivacy.PostFeed || !postValidID(items[0]) {
				return query, errMalformed
			}
			query.ID = items[0]
		case "limit":
			limit, err := strconv.Atoi(items[0])
			if err != nil || limit < 1 || limit > 50 || strconv.Itoa(limit) != items[0] {
				return query, errMalformed
			}
			query.Limit = limit
		case "cursor":
			if !validPostCursor(items[0]) {
				return query, posts.ErrCursorInvalid
			}
			query.Cursor = items[0]
		default:
			return query, errMalformed
		}
	}
	if query.RefreshCursor != "" && !query.Incremental || query.RefreshCursor != "" && query.Cursor != "" {
		return query, errMalformed
	}
	if query.Incremental {
		if _, explicit := values["limit"]; !explicit {
			query.Limit = 5
			if query.Cursor == "" && query.RefreshCursor == "" {
				query.Limit = 10
			}
		}
		if (query.Cursor == "" && query.RefreshCursor == "" && query.Limit != 10) || (query.Cursor != "" || query.RefreshCursor != "") && query.Limit != 5 {
			return query, errMalformed
		}
	}
	return query, nil
}

func validPostCursor(cursor string) bool {
	if len(cursor) < 1 || len(cursor) > 1024 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	return err == nil && len(decoded) > 0 && base64.RawURLEncoding.EncodeToString(decoded) == cursor
}

func feedPreferencesInput(r *http.Request) (posts.FeedPreferences, error) {
	var input posts.FeedPreferences
	object, err := readRequestObject(r, 1024, []string{"blockedChannelIds"}, nil)
	if err != nil {
		return input, err
	}
	values, ok := object["blockedChannelIds"].([]any)
	if !ok {
		return input, errMalformed
	}
	input.BlockedChannelIDs = make([]string, 0, len(values))
	for _, value := range values {
		id, ok := value.(string)
		if !ok {
			return input, errMalformed
		}
		input.BlockedChannelIDs = append(input.BlockedChannelIDs, id)
	}
	if !validFeedPreferences(input) {
		return input, errMalformed
	}
	return input, nil
}

func validFeedPreferences(input posts.FeedPreferences) bool {
	if input.BlockedChannelIDs == nil || len(input.BlockedChannelIDs) > channels.CatalogSize {
		return false
	}
	seen := make(map[string]bool)
	for _, id := range input.BlockedChannelIDs {
		if !postValidID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func postIntent(r *http.Request, route postRoute) (posts.Intent, error) {
	intent := posts.Intent{Operation: route.operation}
	if route.command {
		object, err := readRequestObject(r, posts.MaxRequestBytes, []string{"channelId", "identityId", "title", "body"}, []string{"images", "tags"})
		if err != nil {
			return intent, err
		}
		var e1, e2, e3, e4 error
		intent.Operation = posts.Create
		intent.ChannelID, e1 = stringField(object, "channelId")
		intent.IdentityID, e2 = stringField(object, "identityId")
		intent.Title, e3 = stringField(object, "title")
		intent.Body, e4 = stringField(object, "body")
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			return intent, errMalformed
		}
		intent.Tags, err = parsePostTags(object)
		if err != nil {
			return intent, err
		}
		intent.Images, err = parsePostImages(object)
		if err != nil {
			return intent, err
		}
	} else if route.operation == posts.DeletePost {
		if noBodyOrQuery(r) != nil {
			return intent, errMalformed
		}
		intent.PostID = route.id
	} else {
		required := []string{"expectedAttemptVersion"}
		if route.operation == posts.Retry {
			required = append(required, "title", "body")
		}
		limit := int64(1024)
		if route.operation == posts.Retry {
			limit = posts.MaxRequestBytes
		}
		var optional []string
		if route.operation == posts.Retry {
			optional = []string{"images", "tags"}
		}
		object, err := readRequestObject(r, limit, required, optional)
		if err != nil {
			return intent, err
		}
		version, err := integerField(object, "expectedAttemptVersion", 1, 2147483647)
		if err != nil {
			return intent, err
		}
		intent.TaskID = route.id
		intent.ExpectedAttemptVersion = int32(version)
		if route.operation == posts.Retry {
			var e1, e2 error
			intent.Title, e1 = stringField(object, "title")
			intent.Body, e2 = stringField(object, "body")
			if e1 != nil || e2 != nil {
				return intent, errMalformed
			}
			intent.Tags, err = parsePostTags(object)
			if err != nil {
				return intent, err
			}
			intent.Images, err = parsePostImages(object)
			if err != nil {
				return intent, err
			}
		}
	}
	if _, err := posts.FrameIntent(intent); err != nil {
		return intent, errMalformed
	}
	return intent, nil
}

func parsePostImages(object map[string]any) ([]postmedia.Selection, error) {
	value, exists := object["images"]
	if !exists {
		return nil, nil
	}
	array, ok := value.([]any)
	if !ok || len(array) > postmedia.MaxImages {
		return nil, errMalformed
	}
	items := make([]postmedia.Selection, len(array))
	for i, v := range array {
		o, ok := v.(map[string]any)
		if !ok || fields(o, []string{"mediaId", "sha256", "byteLength", "mimeType", "width", "height"}, nil) != nil {
			return nil, errMalformed
		}
		var e1, e2, e3, e4, e5, e6 error
		var size, w, h int
		items[i].MediaID, e1 = stringField(o, "mediaId")
		items[i].SHA256, e2 = stringField(o, "sha256")
		items[i].MIME, e3 = stringField(o, "mimeType")
		size, e4 = integerField(o, "byteLength", 1, postmedia.MaxBytes)
		w, e5 = integerField(o, "width", 1, postmedia.MaxDimension)
		h, e6 = integerField(o, "height", 1, postmedia.MaxDimension)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
			return nil, errMalformed
		}
		items[i].ByteLength = int(size)
		items[i].Width = int(w)
		items[i].Height = int(h)
	}
	if postmedia.ValidateManifest(items) != nil {
		return nil, errMalformed
	}
	return items, nil
}

func (b *boundary) postBad(w http.ResponseWriter, err error) {
	status, code := 400, "MALFORMED_REQUEST"
	switch {
	case errors.Is(err, errTooLarge):
		status, code = 413, "PAYLOAD_TOO_LARGE"
	case errors.Is(err, errMediaType):
		status, code = 415, "UNSUPPORTED_MEDIA_TYPE"
	case errors.Is(err, posts.ErrCursorInvalid):
		code = "CURSOR_INVALID"
	}
	b.postFail(w, status, code, 0)
}

func (b *boundary) postFail(w http.ResponseWriter, status int, code string, retry int) {
	for _, header := range []string{"Recommendation-Version", "Recommendation-Available", "Recommendation-Context", "Recommendation-Issued-At", "Recommendation-Create-Before", "X-Hot-Rank-Version"} {
		w.Header().Del(header)
	}
	w.Header().Del("Session-Expires-At")
	w.Header().Del("Server-Time")
	if status == 429 && retry > 86400 {
		status = 503
		code = "SERVICE_UNAVAILABLE"
		retry = 0
	}
	if status == 429 {
		if retry < 1 {
			retry = 1
		}
		if retry > 86400 {
			retry = 86400
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
	} else if status == 503 && retry > 0 {
		if retry > 86400 {
			retry = 86400
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
	}
	// posts ErrorBody 严格只含 code/message；重试秒数仅放 HTTP header。
	writeJSON(w, status, errorBody{Error: publicError{Code: code, Message: "请求未能完成，请按原操作核对或重试。"}, RequestID: w.Header().Get("X-Request-ID")})
}

func postBusinessStatus(code string) int {
	switch code {
	case "POST_CONTENT_INVALID":
		return 400
	case "TASK_NOT_FOUND", "POST_NOT_FOUND":
		return 404
	case "POST_IDENTITY_UNAVAILABLE", "POST_CHANNEL_UNAVAILABLE", "POSTING_RESTRICTED", "ACCOUNT_CLOSING", "TASK_NOT_RETRYABLE", "TASK_NOT_HIDEABLE", "TASK_VERSION_CONFLICT", "SELF_BLOCK_REJECTED":
		return 409
	}
	return 0
}

func (b *boundary) postFailure(w http.ResponseWriter, err error) {
	var failure *authprivacy.PostError
	if errors.As(err, &failure) {
		status := postBusinessStatus(failure.Code)
		// 通道列表读的不存在是404；受理命令的同码持久业务拒绝仍是409。
		if failure.Code == "POST_CHANNEL_UNAVAILABLE" && failure.Status == 404 {
			status = 404
		}
		if status == 0 {
			switch failure.Code {
			case "COMMAND_CONFLICT", "COMMAND_SEALED", "RESULT_EXPIRED", "SEARCH_NOT_PREWARMED", "SEARCH_FEEDBACK_DISABLED",
				"SEARCH_FILTERS_DISABLED", "SEARCH_FACETS_DISABLED", "SEARCH_USER_SEARCH_DISABLED", "SEARCH_SUGGESTIONS_DISABLED",
				"SEARCH_INSIGHTS_DISABLED", "SEARCH_COMMENT_SEARCH_DISABLED", "SEARCH_OCR_DISABLED", "SEARCH_INDEX_VERSIONING_DISABLED",
				"SEARCH_INDEX_VERSION_CONFLICT", "SEARCH_INDEX_NOT_EVALUATED", "SEARCH_INDEX_EVALUATION_FAILED",
				"SEARCH_INDEX_NOT_READY", "SEARCH_INDEX_SWITCH_REJECTED", "SEARCH_INDEX_RETIRE_REJECTED",
				"SEARCH_INDEX_NO_ACTIVE_VERSION", "SEARCH_EVAL_ASSETS_UNAVAILABLE":
				status = 409
			case "MODERATION_FORBIDDEN":
				status = 403
			case "SEARCH_CANDIDATE_NOT_FOUND", "OCR_DOCUMENT_NOT_FOUND", "OCR_SOURCE_NOT_FOUND", "SEARCH_INDEX_VERSION_NOT_FOUND":
				status = 404
			case "CURSOR_INVALID", "MALFORMED_REQUEST", "SEARCH_CONFIGURATION_INVALID", "HOT_RANK_BAD_REQUEST", "HOT_RANK_CURSOR_INVALID":
				status = 400
			case "RATE_LIMITED":
				status = 429
			case "COMMENT_SNAPSHOT_TOO_LARGE":
				status = 422
			case "COMMENT_SNAPSHOT_UNAVAILABLE", "COMMENT_SNAPSHOT_CAPACITY", "COMMENT_SNAPSHOT_INTEGRITY":
				status = 503
			case "SERVICE_UNAVAILABLE", "AUTHORIZATION_UNAVAILABLE", "SHARED_RATE_UNAVAILABLE", "RANKINGS_UNAVAILABLE", "HOT_RANK_UNAVAILABLE":
				status = 503
			case "POSTING_RESTRICTED":
				status = 409
			case "POST_EDIT_DELETED", "POST_EDIT_HIDDEN", "POST_EDIT_CONFLICT", "POST_EDIT_MEDIA_LIMIT":
				status = 409
			case "INTERACTION_VERSION_CONFLICT":
				status = 412
			}
		}
		if status != 0 && failure.Status == status {
			b.postFail(w, status, failure.Code, failure.RetryAfter)
			return
		}
	}
	switch {
	case errors.Is(err, authprivacy.ErrAuthenticationFailed):
		b.postFail(w, 401, "AUTHENTICATION_FAILED", 0)
	case errors.Is(err, authprivacy.ErrSessionInvalid):
		b.postFail(w, 401, "SESSION_INVALID", 0)
	case errors.Is(err, authprivacy.ErrSessionReplaced):
		b.postFail(w, 401, "session_replaced", 0)
	case errors.Is(err, authprivacy.ErrAccountUnavailable):
		b.postFail(w, 403, "AUTHENTICATION_FAILED", 0)
	case errors.Is(err, authprivacy.ErrAuthorizationUnavailable):
		b.postFail(w, 503, "AUTHORIZATION_UNAVAILABLE", 0)
	case errors.Is(err, posts.ErrCursorInvalid):
		b.postFail(w, 400, "CURSOR_INVALID", 0)
	default:
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
	}
}

func (b *boundary) writePostResponse(w http.ResponseWriter, response authprivacy.PostResponse, route postRoute, mutation bool) {
	if !validPostTime(response.ExpiresAt) || !validPostTime(response.ServerTime) || !response.ExpiresAt.After(response.ServerTime) {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	value, err := strictPostValue(response.Value, route)
	if window, ok := response.Value.(authprivacy.FeedWindowPreviews); ok {
		value, err = strictContinuationPreviews(window, response, route)
	}
	if err != nil {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	status := 200
	if mutation {
		result, ok := value.(posts.CommandResult)
		if !ok || result.Operation != route.operation {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		if result.State == "REJECTED" {
			if status := postBusinessStatus(result.ErrorCode); status != 0 {
				b.postFail(w, status, result.ErrorCode, 0)
				return
			}
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		if route.operation == posts.Create || route.operation == posts.Retry {
			if result.State != "ACCEPTED" {
				b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
				return
			}
			status = 202
		} else if result.State != "COMMITTED" {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
	}
	encoded, err := json.Marshal(value)
	if err == nil && !route.includeTags && bytes.Contains(encoded, []byte(`"tags":`)) {
		// Older mobile versions reject unknown DTO keys. Strip only after the
		// closed public DTO has passed validation, preserving numeric precision.
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var legacy any
		if err = decoder.Decode(&legacy); err == nil {
			stripPostTagFields(legacy)
			encoded, err = json.Marshal(legacy)
		}
	}
	if err != nil {
		b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
		return
	}
	if response.InteractionVersion != "" && route.kind != authprivacy.PostInteractionBatch {
		if !posts.ValidInteractionVersion(response.InteractionVersion) || !(isPostInteractionKind(route.kind) || isRepostKind(route.kind) && route.kind != authprivacy.PostRepostList || isHiddenPostKind(route.kind)) {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		w.Header().Set("Interaction-Version", response.InteractionVersion)
	}
	if detail, ok := value.(posts.PublicPostResponse); ok && detail.Post.EditedAt != nil {
		at := *detail.Post.EditedAt
		if !validPostTime(at) || at.Before(detail.Post.PublishedAt) || at.After(response.ServerTime) {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
		w.Header().Set("Post-Edited-At", utc(at))
	}
	if response.Recommendation != nil {
		if route.kind != authprivacy.PostFeed || writeRecommendationHeaders(w, response.Recommendation) != nil {
			b.postFail(w, 503, "SERVICE_UNAVAILABLE", 0)
			return
		}
	}
	w.Header().Set("Session-Expires-At", utc(response.ExpiresAt))
	w.Header().Set("Server-Time", utc(response.ServerTime))
	w.WriteHeader(status)
	_, _ = w.Write(append(encoded, '\n'))
}

// 先限定实际 DTO 类型再校验内容，不能把 backend 的任意 row/map 直接序列化。
func strictPostValue(value any, route postRoute) (any, error) {
	if route.incremental {
		p, ok := value.(posts.IncrementalFeedPage)
		if route.kind != authprivacy.PostFeed || !ok || !validNullablePostCursor(p.RefreshCursor) || p.InsertAfter != nil && !postValidID(*p.InsertAfter) {
			return nil, errMalformed
		}
		if route.windowDirection != "older" && p.RefreshCursor == nil || route.windowDirection == "older" && (p.RefreshCursor != nil || p.InsertAfter != nil) || route.windowDirection == "initial" && p.InsertAfter != nil || route.windowDirection == "newer" && p.NextCursor != nil {
			return nil, errMalformed
		}
		route.incremental = false
		v, e := strictPostValue(posts.CrossChannelFeedPage{Items: p.Items, NextCursor: p.NextCursor}, route)
		if e != nil {
			return nil, e
		}
		p.Items = v.(posts.CrossChannelFeedPage).Items
		return p, nil
	}
	if route.kind == postShareRoute {
		return strictPostShareLink(value, route.id)
	}
	if route.edit != "" {
		return strictPostEditValue(value, route)
	}
	if route.block != "" {
		return strictAuthorBlockValue(value, route)
	}
	if isRepostKind(route.kind) {
		return strictRepostValue(value, route)
	}
	if route.kind == hotPostsRoute {
		return strictRankings(value, route)
	}
	if route.kind == hotRankRoute {
		return strictHotRank(value, route)
	}
	if route.command || route.seal || route.operation.Valid() {
		result, ok := value.(posts.CommandResult)
		if p, yes := value.(*posts.CommandResult); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || route.seal && result.State == "UNKNOWN_NOT_OBSERVED" {
			return nil, errMalformed
		}
		if route.operation.Valid() && result.State != "RESULT_EXPIRED" && result.Operation != route.operation {
			return nil, errMalformed
		}
		if !route.seal && route.operation.Valid() {
			switch result.State {
			case "ACCEPTED":
				if route.operation == posts.Create && result.AttemptVersion != 1 || route.operation == posts.Retry && (result.TaskID != route.id || int64(result.AttemptVersion) != int64(route.version)+1) {
					return nil, errMalformed
				}
			case "COMMITTED":
				if route.operation == posts.DeletePost && result.PostID != route.id || (route.operation == posts.Cancel || route.operation == posts.HideTask) && (result.TaskID != route.id || result.AttemptVersion != route.version) {
					return nil, errMalformed
				}
			}
		}
		if _, err := json.Marshal(result); err != nil {
			return nil, err
		}
		return result, nil
	}
	switch route.kind {
	case authprivacy.PostInteractions, authprivacy.PostLikeSet, authprivacy.PostFavoriteSet, authprivacy.PostInteractionBatch:
		return strictPostInteractions(value, route)
	case authprivacy.PostHiddenState, authprivacy.PostHiddenSet:
		result, ok := value.(posts.HiddenPostState)
		if !ok || result.PostID != route.id || !postValidID(result.PostID) || route.enabled != nil && result.Hidden != *route.enabled {
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostViewRecord:
		result, ok := value.(posts.PostView)
		if !ok || result.PostID != route.id || !postValidID(result.PostID) || result.ViewCount < 0 {
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostFeedPreferences:
		result, ok := value.(posts.FeedPreferences)
		if !ok || !validFeedPreferences(result) {
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostComposerContext:
		result, ok := value.(posts.ComposerContext)
		if p, yes := value.(*posts.ComposerContext); yes && p != nil {
			result, ok = *p, true
		}
		if !ok {
			return nil, errMalformed
		}
		switch result.SelectionState {
		case "DEFAULT_AVAILABLE":
			if result.DefaultIdentityID == nil || !postValidID(*result.DefaultIdentityID) {
				return nil, errMalformed
			}
		case "INITIAL_SETUP_REQUIRED", "SELECTION_REQUIRED":
			if result.DefaultIdentityID != nil {
				return nil, errMalformed
			}
		default:
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostTaskDetail:
		result, ok := value.(posts.OwnTaskDetail)
		if p, yes := value.(*posts.OwnTaskDetail); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Task.TaskID != route.id || !validOwnPostTask(result) {
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostTaskList:
		result, ok := value.(posts.OwnTaskList)
		if p, yes := value.(*posts.OwnTaskList); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		for _, task := range result.Items {
			if !validOwnPostTask(task) || !task.Task.Visible || (task.Task.State != posts.Accepted && task.Task.State != posts.Failed) {
				return nil, errMalformed
			}
		}
		return result, nil
	case authprivacy.PostFeed:
		result, ok := value.(posts.CrossChannelFeedPage)
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		result.Items = append([]posts.FeedPost{}, result.Items...)
		for i, post := range result.Items {
			if route.id != "" && post.ChannelID != route.id || post.ViewCount < 0 || !validPublicPostCard(posts.PublicPostCard{PostID: post.PostID, ChannelID: post.ChannelID, Title: post.Title, Author: post.Author, PublishedAt: post.PublishedAt, Tags: post.Tags}) || posts.ValidateContentWithImages(post.Title, post.Body, post.ImageCount) != nil {
				return nil, errMalformed
			}
			if post.ImageSizes != nil {
				if len(post.ImageSizes) != post.ImageCount {
					return nil, errMalformed
				}
				for _, size := range post.ImageSizes {
					if size.Width < 1 || size.Height < 1 || size.Width > 16384 || size.Height > 16384 || int64(size.Width)*int64(size.Height) > 12*1024*1024 {
						return nil, errMalformed
					}
				}
			}
			if !route.preview {
				result.Items[i].ImageSizes = nil
			}
		}
		return result, nil
	case authprivacy.PostAuthor:
		result, ok := value.(posts.AuthorProfilePage)
		if p, yes := value.(*posts.AuthorProfilePage); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || !validPublicAuthor(result.Author) || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		result.Items = append([]posts.FeedPost{}, result.Items...)
		for i, post := range result.Items {
			if post.Author != result.Author || post.ViewCount < 0 || !validPublicPostCard(posts.PublicPostCard{PostID: post.PostID, ChannelID: post.ChannelID, Title: post.Title, Author: post.Author, PublishedAt: post.PublishedAt, Tags: post.Tags}) || posts.ValidateContentWithImages(post.Title, post.Body, post.ImageCount) != nil {
				return nil, errMalformed
			}
			if post.ImageSizes != nil {
				if len(post.ImageSizes) != post.ImageCount {
					return nil, errMalformed
				}
				for _, size := range post.ImageSizes {
					if size.Width < 1 || size.Height < 1 || size.Width > 16384 || size.Height > 16384 || int64(size.Width)*int64(size.Height) > 12*1024*1024 {
						return nil, errMalformed
					}
				}
			}
			if !route.preview {
				result.Items[i].ImageSizes = nil
			}
		}
		return result, nil
	case postTagSuggestionsRoute:
		return strictTagSuggestions(value)
	case postSearchHistoryRoute:
		return strictPostSearchHistory(value)
	case postSearchFeedbackRoute:
		result, ok := value.(posts.SearchFeedbackAck)
		if !ok || !result.Recorded {
			return nil, errMalformed
		}
		return result, nil
	case postSearchSuggestRoute:
		result, ok := value.(posts.SearchSuggestionPage)
		if p, yes := value.(*posts.SearchSuggestionPage); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) {
			return nil, errMalformed
		}
		seen := make(map[string]bool, len(result.Items))
		for _, item := range result.Items {
			if item.Query == "" || utf8.RuneCountInString(item.Query) > 100 || item.Count < 0 || strings.ContainsFunc(item.Query, unicode.IsControl) || seen[strings.ToLower(item.Query)] {
				return nil, errMalformed
			}
			seen[strings.ToLower(item.Query)] = true
		}
		return result, nil
	case userSearchRoute:
		result, ok := value.(posts.UserSearchPage)
		if p, yes := value.(*posts.UserSearchPage); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		if len(result.Items) == 0 && result.NextCursor != nil {
			return nil, errMalformed
		}
		for _, item := range result.Items {
			if item.Author.State != "ACTIVE" || !validPublicAuthor(item.Author) || !postValidID(item.AnchorPostID) {
				return nil, errMalformed
			}
		}
		return result, nil
	case commentSearchRoute:
		return strictCommentSearchPage(value, route)
	case postTagRoute, postSearchRoute, authprivacy.PostChannelFeed, authprivacy.PostLikedList, authprivacy.PostFavoriteList:
		result, ok := value.(posts.FeedPage)
		if p, yes := value.(*posts.FeedPage); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		if (route.kind == postSearchRoute || route.kind == postTagRoute) && len(result.Items) == 0 && result.NextCursor != nil {
			return nil, errMalformed
		}
		if result.Suggestion != "" {
			if route.kind != postSearchRoute || !route.includeSuggestion || len([]rune(result.Suggestion)) > 100 || strings.ContainsAny(result.Suggestion, "\x00\r\n\t") {
				return nil, errMalformed
			}
		}
		if result.Facets != nil {
			if route.kind != postSearchRoute || !route.includeFacets || !validSearchFacets(result.Facets) {
				return nil, errMalformed
			}
		}
		for _, post := range result.Items {
			if (route.kind == authprivacy.PostChannelFeed || (route.kind == postSearchRoute || route.kind == postTagRoute) && route.id != "") && post.ChannelID != route.id || !validPublicPostCard(post) {
				return nil, errMalformed
			}
			if post.Explanation != nil {
				if route.kind != postSearchRoute || !validSearchExplanation(post.Explanation, route.includeReasons) {
					return nil, errMalformed
				}
			}
		}
		return result, nil
	case authprivacy.PostDetail:
		result, ok := value.(posts.PublicPostResponse)
		if p, yes := value.(*posts.PublicPostResponse); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Post.PostID != route.id || !validPublicPostCard(posts.PublicPostCard{PostID: result.Post.PostID, ChannelID: result.Post.ChannelID, Title: result.Post.Title, Author: result.Post.Author, PublishedAt: result.Post.PublishedAt, Tags: result.Post.Tags}) || posts.ValidateContentWithImages(result.Post.Title, result.Post.Body, result.Post.ImageCount) != nil {
			return nil, errMalformed
		}
		return result, nil
	case authprivacy.PostOwnList:
		result, ok := value.(posts.OwnPostPage)
		if p, yes := value.(*posts.OwnPostPage); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.Items == nil || !validPostPageSize(len(result.Items), route.limit) || !validNullablePostCursor(result.NextCursor) {
			return nil, errMalformed
		}
		for _, post := range result.Items {
			if !validPublicPostCard(post.Post) || post.Post.Author.State != "ACTIVE" || !post.ServerSortAt.Equal(post.Post.PublishedAt) {
				return nil, errMalformed
			}
		}
		return result, nil
	case authprivacy.PostCapabilities:
		result, ok := value.(posts.OwnPostCapabilities)
		if p, yes := value.(*posts.OwnPostCapabilities); yes && p != nil {
			result, ok = *p, true
		}
		if !ok || result.PostID != route.id || !postValidID(result.PostID) || !result.CanDelete || result.CanEdit && !route.editCapabilities {
			return nil, errMalformed
		}
		return result, nil
	}
	return nil, errMalformed
}

func postValidID(id string) bool { _, err := posts.ParseResourceID(id); return err == nil }

func validPostPageSize(size, limit int) bool {
	return limit >= 1 && limit <= 50 && size <= limit
}

func validNullablePostCursor(value *string) bool { return value == nil || validPostCursor(*value) }

func validPublicAuthor(author posts.PublicAuthor) bool {
	if author.State == "ACTIVE" && (!utf8.ValidString(author.Nickname) || len(author.Nickname) > 512) {
		return false
	}
	_, err := json.Marshal(author)
	return err == nil
}

func validPublicPostCard(post posts.PublicPostCard) bool {
	if !postValidID(post.PostID) || !postValidID(post.ChannelID) || !validPostTime(post.PublishedAt) || posts.ValidateContent(post.Title, "正文") != nil || !posts.ValidTags(post.Tags) {
		return false
	}
	return validPublicAuthor(post.Author)
}

func validPostTime(value time.Time) bool {
	return !value.IsZero() && value.Year() >= 1 && value.Year() <= 9999 && value.Location() == time.UTC
}

func validOwnPostTask(detail posts.OwnTaskDetail) bool {
	task := detail.Task
	if !postValidID(task.TaskID) || !postValidID(task.PostID) || !postValidID(task.ChannelID) || !postValidID(task.IdentityID) || task.AttemptVersion < 1 || !validPostTime(task.AcceptedAt) || !task.ServerSortAt.Equal(task.AcceptedAt) || !validPostTime(task.ServerSortAt) || task.ContentAvailable != (detail.Content != nil) {
		return false
	}
	if detail.Content != nil && posts.ValidateContentWithImages(detail.Content.Title, detail.Content.Body, detail.Content.ImageCount) != nil || detail.Content != nil && !posts.ValidTags(detail.Content.Tags) {
		return false
	}
	// 已公开任务可核对其公开文字，但不能重建 pending/failed 卡片或维护权限。
	if !task.Visible && (task.CanHide || task.CanCancel || task.CanRetry || task.ContentAvailable && task.State != posts.Published) {
		return false
	}
	if task.TerminalAt != nil && task.TerminalAt.Before(task.AcceptedAt) {
		return false
	}
	switch task.State {
	case posts.Accepted:
		return task.TerminalAt == nil && task.FailureCode == nil && !task.CanRetry && !task.CanHide
	case posts.Failed:
		if task.TerminalAt == nil || !validPostTime(*task.TerminalAt) || task.FailureCode == nil || task.CanCancel {
			return false
		}
		if task.CanRetry && (!task.ContentAvailable || !task.Visible) {
			return false
		}
		return *task.FailureCode == "PUBLICATION_FAILED" || *task.FailureCode == "PUBLISHING_STOPPED" || *task.FailureCode == "IDENTITY_INACTIVE"
	case posts.Published, posts.Cancelled:
		return task.TerminalAt != nil && validPostTime(*task.TerminalAt) && task.FailureCode == nil && !task.CanRetry && !task.CanHide && !task.CanCancel && !task.Visible && (task.State != posts.Cancelled || detail.Content == nil)
	}
	return false
}

func stripPostTagFields(value any) {
	switch value := value.(type) {
	case map[string]any:
		delete(value, "tags")
		for _, child := range value {
			stripPostTagFields(child)
		}
	case []any:
		for _, child := range value {
			stripPostTagFields(child)
		}
	}
}

// validSearchExplanation bounds the optional explanation to safe, client-safe
// fields. Internal ranks/scores are not part of the DTO.
func validSearchExplanation(ex *posts.SearchExplanation, allowReasons bool) bool {
	if ex == nil {
		return true
	}
	if len(ex.MatchedFields) > 3 || len([]rune(ex.Snippet)) > 256 {
		return false
	}
	seen := make(map[string]bool, len(ex.MatchedFields))
	for _, f := range ex.MatchedFields {
		if (f != "title" && f != "tags" && f != "body") || seen[f] {
			return false
		}
		seen[f] = true
	}
	for _, r := range ex.Snippet {
		if r == 0 || (r < 0x20 && r != '\t' && r != '\n') || r == 0x7f {
			return false
		}
	}
	if !allowReasons {
		return len(ex.Reasons) == 0 && ex.SnippetSource == "" && ex.OcrSnippet == ""
	}
	if len(ex.Reasons) > 6 {
		return false
	}
	reasonSeen := make(map[string]bool, len(ex.Reasons))
	for _, reason := range ex.Reasons {
		if !posts.ValidSearchReason(reason) || reasonSeen[reason] {
			return false
		}
		reasonSeen[reason] = true
	}
	if !posts.ValidSnippetSource(ex.SnippetSource) || len([]rune(ex.OcrSnippet)) > 256 {
		return false
	}
	for _, r := range ex.OcrSnippet {
		if r == 0 || (r < 0x20 && r != '\t' && r != '\n') || r == 0x7f {
			return false
		}
	}
	return true
}

func validSearchFacets(f *posts.SearchFacets) bool {
	if f == nil || f.Total < 0 || len(f.Tags) > 20 {
		return false
	}
	seen := make(map[string]bool, len(f.Tags))
	for _, tag := range f.Tags {
		if !posts.ValidFilterTagValue(tag.Value) || tag.Count < 0 || seen[strings.ToLower(tag.Value)] {
			return false
		}
		seen[strings.ToLower(tag.Value)] = true
	}
	if f.HasImages != nil && (f.HasImages.With < 0 || f.HasImages.Without < 0) {
		return false
	}
	return true
}
