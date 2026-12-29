package posts

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	SearchRelevance    = "relevance"
	SearchLatest       = "latest"
	SearchHistoryLimit = 20
)

type SearchQuery struct {
	Keyword       string
	ChannelID     string
	PostID        string
	Sort          string
	Cursor        string
	Limit         int
	RecordHistory bool
	// Mode is the optional request mode: "" (omitted, defaults to hybrid),
	// "hybrid" or "lexical". It never changes existing request semantics.
	Mode string
	// IncludeExplanation is set only when the client explicitly opts into the
	// backward-compatible explanation extension (X-Search-Explanation: v1).
	IncludeExplanation bool
	// IncludeSuggestion opts into the optional FeedPage.Suggestion field via
	// the X-Search-Suggestion: v1 request header; omitted keeps legacy DTO.
	IncludeSuggestion bool
	// Phase-three optional extensions. Filters are normalized before use and
	// bound into the encrypted cursor; facets are returned only when requested
	// and enabled by configuration.
	Filters       SearchFilters
	IncludeFacets bool
	// IncludeReasons opts into the X-Search-Reasons: v1 explanation reason
	// labels/source metadata (which also enables the base explanation DTO).
	IncludeReasons bool
	// DebugExport is admin-only: request an auditable diagnostic report export.
	DebugExport bool
}

type SearchHistory struct {
	Items []string `json:"items"`
}

type SearchHistoryChange struct {
	Action    string
	ChannelID string
	Keyword   string
}

func NormalizeSearchKeyword(keyword string) (string, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" || !utf8.ValidString(keyword) || utf8.RuneCountInString(keyword) > 100 || strings.ContainsFunc(keyword, unicode.IsControl) {
		return "", ErrInvalidIntent
	}
	return keyword, nil
}

// SearchFeedbackAck is the body returned by the optional search feedback
// endpoint after an anonymized event was stored.
type SearchFeedbackAck struct {
	Recorded bool `json:"recorded"`
}
