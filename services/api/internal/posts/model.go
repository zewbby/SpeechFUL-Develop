// Package posts 定义文字发布的纯协议边界；授权和数据库事务由 C 服务负责。
package posts

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/postmedia"
)

var (
	ErrInvalidID         = errors.New("invalid post resource ID")
	ErrInvalidCommandKey = errors.New("invalid post command key")
	ErrContentInvalid    = errors.New("post content invalid")
	ErrPayloadTooLarge   = errors.New("post payload too large")
	ErrInvalidIntent     = errors.New("invalid post command intent")
	ErrCursorInvalid     = errors.New("post cursor invalid")
)

type Operation string

const (
	Create     Operation = "CREATE"
	Retry      Operation = "RETRY"
	Cancel     Operation = "CANCEL"
	DeletePost Operation = "DELETE_POST"
	HideTask   Operation = "HIDE_TASK"
)

func (o Operation) Valid() bool {
	return o == Create || o == Retry || o == Cancel || o == DeletePost || o == HideTask
}

type CreatePostInput struct {
	Tags       []string              `json:"tags,omitempty"`
	ChannelID  string                `json:"channelId"`
	IdentityID string                `json:"identityId"`
	Title      string                `json:"title"`
	Body       string                `json:"body"`
	Images     []postmedia.Selection `json:"images,omitempty"`
}

type RetryInput struct {
	Tags                   []string              `json:"tags,omitempty"`
	ExpectedAttemptVersion int32                 `json:"expectedAttemptVersion"`
	Title                  string                `json:"title"`
	Body                   string                `json:"body"`
	Images                 []postmedia.Selection `json:"images,omitempty"`
}

type AttemptVersionInput struct {
	ExpectedAttemptVersion int32 `json:"expectedAttemptVersion"`
}

type SealInput struct {
	Operation     Operation `json:"operation"`
	RequestDigest string    `json:"requestDigest"`
}

type TaskState string

const (
	Accepted  TaskState = "ACCEPTED"
	Published TaskState = "PUBLISHED"
	Failed    TaskState = "FAILED"
	Cancelled TaskState = "CANCELLED"
)

// CommandResult 是历史命令事实，不随当前任务状态变化。
// 统一内部结构经过分支序列化，防止把其他操作字段混进严格 DTO。
type CommandResult struct {
	State          string
	Operation      Operation
	TaskID         string
	PostID         string
	AttemptVersion int32
	TaskState      TaskState
	ErrorCode      string
	Reason         string
}

func (r CommandResult) MarshalJSON() ([]byte, error) {
	m := map[string]any{"state": r.State}
	switch r.State {
	case "UNKNOWN_NOT_OBSERVED", "RESULT_EXPIRED":
	case "ACCEPTED":
		if (r.Operation != Create && r.Operation != Retry) || !validID(r.TaskID) || !validID(r.PostID) || r.AttemptVersion < 1 {
			return nil, ErrInvalidIntent
		}
		m["operation"], m["taskId"], m["postId"], m["attemptVersion"] = r.Operation, r.TaskID, r.PostID, r.AttemptVersion
	case "COMMITTED":
		m["operation"] = r.Operation
		switch r.Operation {
		case Cancel, HideTask:
			if !validID(r.TaskID) || r.AttemptVersion < 1 {
				return nil, ErrInvalidIntent
			}
			m["taskId"], m["attemptVersion"] = r.TaskID, r.AttemptVersion
			if r.Operation == Cancel {
				if r.TaskState != Cancelled && r.TaskState != Published && r.TaskState != Failed {
					return nil, ErrInvalidIntent
				}
				m["taskState"] = r.TaskState
			}
		case DeletePost:
			if !validID(r.PostID) {
				return nil, ErrInvalidIntent
			}
			m["postId"] = r.PostID
		default:
			return nil, ErrInvalidIntent
		}
	case "REJECTED":
		if !r.Operation.Valid() || !validRejection(r.ErrorCode) {
			return nil, ErrInvalidIntent
		}
		m["operation"], m["errorCode"] = r.Operation, r.ErrorCode
	case "NOT_ACCEPTED":
		if !r.Operation.Valid() || r.Reason != "COMMAND_SEALED" {
			return nil, ErrInvalidIntent
		}
		m["operation"], m["reason"] = r.Operation, r.Reason
	default:
		return nil, ErrInvalidIntent
	}
	return json.Marshal(m)
}

func validRejection(code string) bool {
	switch code {
	case "POST_CONTENT_INVALID", "POST_IDENTITY_UNAVAILABLE", "POST_CHANNEL_UNAVAILABLE", "POSTING_RESTRICTED", "ACCOUNT_CLOSING", "TASK_NOT_FOUND", "TASK_NOT_RETRYABLE", "TASK_NOT_HIDEABLE", "TASK_VERSION_CONFLICT", "POST_NOT_FOUND":
		return true
	}
	return false
}

type OwnTaskSummary struct {
	TaskID           string     `json:"taskId"`
	PostID           string     `json:"postId"`
	ChannelID        string     `json:"channelId"`
	IdentityID       string     `json:"identityId"`
	AttemptVersion   int32      `json:"attemptVersion"`
	State            TaskState  `json:"state"`
	AcceptedAt       time.Time  `json:"acceptedAt"`
	ServerSortAt     time.Time  `json:"serverSortAt"`
	TerminalAt       *time.Time `json:"terminalAt"`
	FailureCode      *string    `json:"failureCode"`
	Visible          bool       `json:"visible"`
	ContentAvailable bool       `json:"contentAvailable"`
	CanRetry         bool       `json:"canRetry"`
	CanCancel        bool       `json:"canCancel"`
	CanHide          bool       `json:"canHide"`
}

type OwnTaskContent struct {
	Tags       []string `json:"tags,omitempty"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	ImageCount int      `json:"imageCount,omitempty"`
}

type OwnTaskDetail struct {
	Task    OwnTaskSummary  `json:"task"`
	Content *OwnTaskContent `json:"content"`
}

type OwnTaskList struct {
	Items      []OwnTaskDetail `json:"items"`
	NextCursor *string         `json:"nextCursor"`
}

// PublicAuthor 没有账号或身份 ID；活动与失效分支的字段互不混用。
type PublicAuthor struct {
	State     string
	Nickname  string
	ShortCode string
	Avatar    string
}

func (a PublicAuthor) MarshalJSON() ([]byte, error) {
	switch a.State {
	case "ACTIVE":
		if a.Nickname == "" || !postmedia.ValidAvatarReference(a.Avatar) {
			return nil, ErrInvalidIntent
		}
		return json.Marshal(struct {
			State    string `json:"state"`
			Nickname string `json:"nickname"`
			Avatar   string `json:"avatar"`
		}{a.State, a.Nickname, a.Avatar})
	case "DELETED", "ACCOUNT_CLOSED":
		if !ValidShortCode(a.ShortCode) || a.Avatar != "inactive-v1" {
			return nil, ErrInvalidIntent
		}
		return json.Marshal(struct {
			State     string `json:"state"`
			ShortCode string `json:"shortCode"`
			Avatar    string `json:"avatar"`
		}{a.State, a.ShortCode, a.Avatar})
	default:
		return nil, ErrInvalidIntent
	}
}

type PublicPostCard struct {
	Tags        []string           `json:"tags,omitempty"`
	PostID      string             `json:"postId"`
	ChannelID   string             `json:"channelId"`
	Title       string             `json:"title"`
	Author      PublicAuthor       `json:"author"`
	PublishedAt time.Time          `json:"publishedAt"`
	Explanation *SearchExplanation `json:"explanation,omitempty"`
}

// SearchExplanation is the optional, client-ignorable result explanation.
// It contains only matched field names and a bounded body snippet; internal
// route ranks and fused scores are never exposed here.
type SearchExplanation struct {
	MatchedFields []string `json:"matchedFields,omitempty"`
	Snippet       string   `json:"snippet,omitempty"`
	Semantic      bool     `json:"semantic,omitempty"`
	// Phase-three reason labels and source metadata are only emitted for
	// X-Search-Reasons: v1 clients. They never contain internal scores.
	Reasons       []string `json:"reasons,omitempty"`
	SnippetSource string   `json:"snippetSource,omitempty"`
	OcrSnippet    string   `json:"ocrSnippet,omitempty"`
}

type PublicPost struct {
	Tags         []string     `json:"tags,omitempty"`
	PostID       string       `json:"postId"`
	ChannelID    string       `json:"channelId"`
	Title        string       `json:"title"`
	Body         string       `json:"body"`
	ImageCount   int          `json:"imageCount,omitempty"`
	Author       PublicAuthor `json:"author"`
	PublishedAt  time.Time    `json:"publishedAt"`
	EditedAt     *time.Time   `json:"-"`
	ImagesEdited bool         `json:"-"`
}

type PostView struct {
	PostID    string `json:"postId"`
	ViewCount int64  `json:"viewCount"`
}

type FeedPreferences struct {
	BlockedChannelIDs []string `json:"blockedChannelIds"`
}

type ImageSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}
type FeedPost struct {
	PublicPost
	ViewCount  int64       `json:"viewCount"`
	ImageSizes []ImageSize `json:"imageSizes,omitempty"`
}

type CrossChannelFeedPage struct {
	Items      []FeedPost `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

// IncrementalFeedPage is opt-in; legacy strict clients keep their old shape.
// InsertAfter is a public post anchor, never a private sorting ordinal.
type IncrementalFeedPage struct {
	Items           []FeedPost          `json:"items"`
	NextCursor      *string             `json:"nextCursor"`
	RefreshCursor   *string             `json:"refreshCursor"`
	InsertAfter     *string             `json:"insertAfter"`
	RefreshPosition FeedRefreshPosition `json:"-"`
}

// AuthorProfilePage anchors a public profile to a source post so no identity
// or account selector crosses the API boundary.
type AuthorProfilePage struct {
	Author     PublicAuthor `json:"author"`
	Items      []FeedPost   `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

type PublicPostResponse struct {
	Post PublicPost `json:"post"`
}

type FeedPage struct {
	Items      []PublicPostCard `json:"items"`
	NextCursor *string          `json:"nextCursor"`
	// Suggestion is an optional opt-in "did you mean" hint. It is populated
	// only when the client sends X-Search-Suggestion: v1 and phase-two query
	// understanding found a bounded dictionary/pinyin/typo correction.
	Suggestion string `json:"suggestion,omitempty"`
	// Facets is an optional phase-three extension returned only when the
	// request includes includeFacets=true and facets are enabled.
	Facets *SearchFacets `json:"facets,omitempty"`
}

type OwnPostCard struct {
	Post         PublicPostCard `json:"post"`
	ServerSortAt time.Time      `json:"serverSortAt"`
}

type OwnPostPage struct {
	Items      []OwnPostCard `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

type OwnPostCapabilities struct {
	PostID    string `json:"postId"`
	CanDelete bool   `json:"canDelete"`
	CanEdit   bool   `json:"canEdit"`
}

type ComposerContext struct {
	SelectionState    string  `json:"selectionState"`
	DefaultIdentityID *string `json:"defaultIdentityId"`
}

// HiddenPostState is private to the authenticated account.
type HiddenPostState struct {
	PostID string `json:"postId"`
	Hidden bool   `json:"hidden"`
}

// BlockedAuthor is a private snapshot of an account the viewer blocked. The
// public author projection carries no identity or account identifier.
type BlockedAuthor struct {
	BlockID   string       `json:"blockId"`
	Author    PublicAuthor `json:"author"`
	BlockedAt time.Time    `json:"blockedAt"`
}

type BlockedAuthorPage struct {
	Items []BlockedAuthor `json:"items"`
}

// AuthorBlockReceipt confirms a new or repeated account block.
type AuthorBlockReceipt struct {
	BlockID   string       `json:"blockId"`
	State     string       `json:"state"`
	Author    PublicAuthor `json:"author"`
	BlockedAt time.Time    `json:"blockedAt"`
}

// AuthorBlockRemoval confirms an idempotent unblock; ABSENT means the record
// was already gone.
type AuthorBlockRemoval struct {
	BlockID string `json:"blockId"`
	State   string `json:"state"`
}
