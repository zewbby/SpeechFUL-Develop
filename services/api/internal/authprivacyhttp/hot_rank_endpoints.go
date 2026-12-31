package authprivacyhttp

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/authprivacy"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

const hotRankRoute authprivacy.PostReadKind = "hotRank"

var hotRankVersionPattern = regexp.MustCompile(`^[0-9]{12}:[0-9a-f]{8}$`)

type hotRankBackend interface {
	ReadHotRank(context.Context, [32]byte, authprivacy.HotRankQuery) (authprivacy.PostResponse, error)
}

func hotRankBadRequest() error {
	return &authprivacy.PostError{Code: "HOT_RANK_BAD_REQUEST", Status: 400}
}

func hotRankUnavailable() error {
	return &authprivacy.PostError{Code: "HOT_RANK_UNAVAILABLE", Status: 503, RetryAfter: 5}
}

func allowsHotRankQuery(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	route, err := parsePostRoute(r.URL.Path)
	return err == nil && route.kind == hotRankRoute
}

func parseHotRankQuery(r *http.Request) (authprivacy.HotRankQuery, error) {
	query := authprivacy.HotRankQuery{Channel: "all", Limit: 20}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(body) != 0 {
			return query, hotRankBadRequest()
		}
	}
	if r.URL.ForceQuery {
		return query, hotRankBadRequest()
	}
	if r.URL.RawQuery == "" {
		return query, nil
	}
	for _, part := range strings.Split(r.URL.RawQuery, "&") {
		pair := strings.SplitN(part, "=", 2)
		if len(pair) != 2 || pair[0] == "" {
			return query, hotRankBadRequest()
		}
		if pair[1] == "" {
			if pair[0] == "cursor" {
				return query, &authprivacy.PostError{Code: "HOT_RANK_CURSOR_INVALID", Status: 400}
			}
			return query, hotRankBadRequest()
		}
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return query, hotRankBadRequest()
	}
	for name, items := range values {
		if len(items) != 1 {
			return query, hotRankBadRequest()
		}
		switch name {
		case "channel":
			if items[0] != "all" {
				if _, err := posts.ParseResourceID(items[0]); err != nil {
					return query, hotRankBadRequest()
				}
			}
			query.Channel = items[0]
		case "limit":
			limit, err := strconv.Atoi(items[0])
			if err != nil || limit < 1 || limit > 50 || strconv.Itoa(limit) != items[0] {
				return query, hotRankBadRequest()
			}
			query.Limit = limit
		case "cursor":
			if len(items[0]) > 1024 {
				return query, &authprivacy.PostError{Code: "HOT_RANK_CURSOR_INVALID", Status: 400}
			}
			query.Cursor = items[0]
		default:
			return query, hotRankBadRequest()
		}
	}
	return query, nil
}

func (b *boundary) communityHotRank(w http.ResponseWriter, r *http.Request, backend PostBackend, bearer [32]byte) {
	w.Header().Set("Cache-Control", "private, no-store")
	query, err := parseHotRankQuery(r)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	hotRank, ok := backend.(hotRankBackend)
	if !ok {
		b.postFailure(w, hotRankUnavailable())
		return
	}
	response, err := hotRank.ReadHotRank(r.Context(), bearer, query)
	if err != nil {
		b.postFailure(w, err)
		return
	}
	if page, ok := response.Value.(authprivacy.HotRankPage); ok && page.Version != "" {
		w.Header().Set("X-Hot-Rank-Version", page.Version)
	}
	route := postRoute{kind: hotRankRoute, methods: "GET", limit: query.Limit}
	b.writePostResponse(w, response, route, false)
}

func strictHotRank(value any, route postRoute) (any, error) {
	page, ok := value.(authprivacy.HotRankPage)
	if !ok || !hotRankVersionPattern.MatchString(page.Version) || page.Version[:12] == "000000000000" ||
		!strictHotRankChannel(page.ChannelID) || page.Items == nil ||
		route.limit < 1 || route.limit > 50 || len(page.Items) > route.limit {
		return nil, errMalformed
	}
	bucketUnix, err := strconv.ParseInt(page.Version[:12], 10, 64)
	if err != nil || bucketUnix <= 0 ||
		time.Unix(bucketUnix, 0).UTC().Format(time.RFC3339) != page.BucketAt {
		return nil, errMalformed
	}
	if _, err = time.Parse(time.RFC3339, page.BucketAt); err != nil {
		return nil, errMalformed
	}
	previousRank := 0
	seenPosts := make(map[string]bool, len(page.Items))
	for _, item := range page.Items {
		if item.Rank < 1 || item.Rank > 100 || item.Rank <= previousRank ||
			!postValidID(item.PostID) || seenPosts[item.PostID] ||
			item.Title == "" || item.Views < 0 {
			return nil, errMalformed
		}
		previousRank = item.Rank
		seenPosts[item.PostID] = true
	}
	if page.NextCursor != nil {
		if len(page.Items) == 0 ||
			!authprivacy.HotRankCursorMatches(*page.NextCursor, page.Version, page.Items[len(page.Items)-1].Rank) {
			return nil, errMalformed
		}
	}
	return page, nil
}

func strictHotRankChannel(channel string) bool {
	if channel == "all" {
		return true
	}
	_, err := posts.ParseResourceID(channel)
	return err == nil
}
