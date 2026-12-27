package posts

import "time"

// UserSearchCard is the privacy-preserving public result of phase-three user
// search. It exposes only public author projection fields plus a visible
// anchor post used by the existing author profile endpoint.
type UserSearchCard struct {
	Author       PublicAuthor `json:"author"`
	AnchorPostID string       `json:"anchorPostId"`
}

type UserSearchPage struct {
	Items      []UserSearchCard `json:"items"`
	NextCursor *string          `json:"nextCursor"`
}

// UserSearchInput is the optional independent user/author search request.
type UserSearchInput struct {
	Keyword string
	Cursor  string
	Limit   int
}

// CommentSearchInput is the optional independent comment/reply search request.
type CommentSearchInput struct {
	Keyword   string
	ChannelID string
	PostID    string
	Sort      string
	Cursor    string
	Limit     int
	Filters   SearchFilters
}

// CommentSearchCard points to a visible comment and its containing post. The
// snippet is bounded and never includes deleted, hidden or private content.
type CommentSearchCard struct {
	CommentID     string       `json:"commentId"`
	PostID        string       `json:"postId"`
	RootCommentID string       `json:"rootCommentId,omitempty"`
	PostChannelID string       `json:"postChannelId"`
	PostTitle     string       `json:"postTitle"`
	Author        PublicAuthor `json:"author"`
	Snippet       string       `json:"snippet"`
	HitSource     string       `json:"hitSource"`
	PublishedAt   time.Time    `json:"publishedAt"`
}

type CommentSearchPage struct {
	Items      []CommentSearchCard `json:"items"`
	NextCursor *string             `json:"nextCursor"`
}

// SearchSuggestionItem is an aggregate-only hot/prefix suggestion. Counts are
// thresholded aggregate counts and never identify a user or session.
type SearchSuggestionItem struct {
	Query string `json:"query"`
	Count int64  `json:"count"`
}

type SearchSuggestionPage struct {
	Items []SearchSuggestionItem `json:"items"`
}

// PostSearchSuggestionInput is the optional suggestion request.
type PostSearchSuggestionInput struct {
	Prefix string
	Limit  int
}
