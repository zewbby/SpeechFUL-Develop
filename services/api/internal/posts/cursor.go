package posts

import (
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/channels"
)

const (
	CursorReposts       = "reposts"
	CursorChannel       = "channel"
	CursorOwn           = "own"
	CursorAuthor        = "author"
	CursorLiked         = "liked"
	CursorFavorites     = "favorites"
	CursorTask          = "task"
	CursorFeed          = "feed"
	CursorFeedWindow    = "feed-window"
	CursorSearch        = "search"
	CursorUserSearch    = "user-search"
	CursorCommentSearch = "comment-search"
	CursorTags          = "tags"
	CursorTTL           = 30 * time.Minute
)

type CursorPosition struct {
	IdentityID     string    `json:"identityId,omitempty"`
	Scope          string    `json:"scope"`
	AccountID      string    `json:"accountId"`
	ChannelID      string    `json:"channelId"`
	Ceiling        int64     `json:"ceiling"`
	LastAt         time.Time `json:"lastAt"`
	LastOrdinal    int64     `json:"lastOrdinal"`
	LastID         string    `json:"lastId"`
	Limit          int       `json:"limit"`
	ExpiresAt      time.Time `json:"expiresAt"`
	FilterRevision int64     `json:"filterRevision,omitempty"`
	SearchKey      string    `json:"searchKey,omitempty"`
	SearchGroups   string    `json:"searchGroups,omitempty"`
	SearchGroup    int       `json:"searchGroup,omitempty"`
	SearchRank     int       `json:"searchRank,omitempty"`
	SearchRevision int64     `json:"searchRevision,omitempty"`
	// Phase-one hybrid search binding. Empty fields preserve legacy lexical
	// cursors created before the feature existed.
	SearchMode        string  `json:"sm,omitempty"`
	SearchRequestMode string  `json:"srm,omitempty"`
	SearchBinding     string  `json:"sb,omitempty"`
	SearchScore       float64 `json:"ss,omitempty"`
	SearchLastID      string  `json:"sl,omitempty"`
	SearchRankBinding string  `json:"srb,omitempty"`
	// Phase-three structured filter binding. Empty for legacy/no-filter
	// cursors so existing cursor payloads remain compatible.
	SearchFilters string `json:"sf,omitempty"`
	// UserSearchName stores the last ordered nickname for the dedicated user
	// search crawl cursor (scope user-search).
	UserSearchName string `json:"usn,omitempty"`
	// CommentCeiling freezes the comment publication time upper bound for the
	// dedicated comment-search cursor (scope comment-search).
	CommentCeiling *time.Time `json:"cce,omitempty"`
}

type CursorCodec struct {
	aead cipher.AEAD
	aad  []byte
}

func NewCursorCodec(key []byte, environment string) (*CursorCodec, error) {
	if len(key) != 32 || zeroKey(key) || len(environment) < 1 || len(environment) > 512 {
		return nil, ErrCursorInvalid
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrCursorInvalid
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrCursorInvalid
	}
	aad := append([]byte("HNUHOLE/POST-CURSOR/V1"), 0)
	aad = binary.BigEndian.AppendUint32(aad, uint32(len(environment)))
	aad = append(aad, environment...)
	return &CursorCodec{aead: aead, aad: aad}, nil
}

// Encode 加密全部定位字段；外部只见版本、随机 nonce 和认证密文。
func (c *CursorCodec) Encode(position CursorPosition) (string, error) {
	if !validPosition(position) {
		return "", ErrCursorInvalid
	}
	position.LastAt = position.LastAt.UTC()
	position.ExpiresAt = position.ExpiresAt.UTC()
	// Pack directory UUIDs inside the authenticated payload to retain the
	// existing 1024-character wire bound as the catalog grows.
	if position.SearchGroups != "" {
		packed := make([]byte, 0, 16*channels.CatalogSize)
		for _, group := range strings.Split(position.SearchGroups, ",") {
			id, err := uuid.Parse(group)
			if err != nil {
				return "", ErrCursorInvalid
			}
			packed = append(packed, id[:]...)
		}
		position.SearchGroups = "v2:" + base64.RawURLEncoding.EncodeToString(packed)
	}
	plaintext, err := json.Marshal(position)
	if err != nil {
		return "", ErrCursorInvalid
	}
	version := byte(1)
	payload := plaintext
	if len(plaintext) > 256 {
		var compressed bytes.Buffer
		zw, zerr := flate.NewWriter(&compressed, flate.BestSpeed)
		if zerr == nil {
			_, _ = zw.Write(plaintext)
			_ = zw.Close()
			if compressed.Len() > 0 && compressed.Len() < len(plaintext) {
				payload, version = compressed.Bytes(), 2
			}
		}
	}
	raw := make([]byte, 1+c.aead.NonceSize())
	raw[0] = version
	if _, err := io.ReadFull(rand.Reader, raw[1:]); err != nil {
		return "", err
	}
	raw = c.aead.Seal(raw, raw[1:], payload, c.aad)
	token := base64.RawURLEncoding.EncodeToString(raw)
	if len(token) > 1024 {
		return "", ErrCursorInvalid
	}
	return token, nil
}

// Decode binds account, scope, channel, limit and feed preference revision.
// 可信截止时间必须取最终授权事务的 TrustedAt；cursor 本身不授访问权。
func (c *CursorCodec) Decode(token string, expected CursorPosition, trustedAt time.Time) (CursorPosition, error) {
	if len(token) < 1 || len(token) > 1024 || trustedAt.IsZero() {
		return CursorPosition{}, ErrCursorInvalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	nonceLength := c.aead.NonceSize()
	if err != nil || len(raw) < 1+nonceLength+c.aead.Overhead() || (raw[0] != 1 && raw[0] != 2) || base64.RawURLEncoding.EncodeToString(raw) != token {
		return CursorPosition{}, ErrCursorInvalid
	}
	plaintext, err := c.aead.Open(nil, raw[1:1+nonceLength], raw[1+nonceLength:], c.aad)
	if err != nil {
		return CursorPosition{}, ErrCursorInvalid
	}
	var position CursorPosition
	payload := plaintext
	if raw[0] == 2 {
		zr := flate.NewReader(bytes.NewReader(plaintext))
		decompressed, derr := io.ReadAll(io.LimitReader(zr, 16385))
		_ = zr.Close()
		if derr != nil || len(decompressed) > 16384 {
			return CursorPosition{}, ErrCursorInvalid
		}
		payload = decompressed
	} else if raw[0] != 1 {
		return CursorPosition{}, ErrCursorInvalid
	}
	if json.Unmarshal(payload, &position) != nil {
		return CursorPosition{}, ErrCursorInvalid
	}
	if strings.HasPrefix(position.SearchGroups, "v2:") {
		encoded := strings.TrimPrefix(position.SearchGroups, "v2:")
		packed, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if err != nil || len(packed) == 0 || len(packed)%16 != 0 || len(packed) > 16*channels.CatalogSize || base64.RawURLEncoding.EncodeToString(packed) != encoded {
			return CursorPosition{}, ErrCursorInvalid
		}
		groups := make([]string, 0, len(packed)/16)
		for offset := 0; offset < len(packed); offset += 16 {
			id, _ := uuid.FromBytes(packed[offset : offset+16])
			groups = append(groups, id.String())
		}
		position.SearchGroups = strings.Join(groups, ",")
	}
	if !validPosition(position) || position.Scope != expected.Scope || position.IdentityID != expected.IdentityID || position.AccountID != expected.AccountID || position.ChannelID != expected.ChannelID || position.Limit != expected.Limit || position.FilterRevision != expected.FilterRevision || position.SearchKey != expected.SearchKey || position.SearchFilters != expected.SearchFilters || !trustedAt.Before(position.ExpiresAt) || position.ExpiresAt.After(trustedAt.Add(CursorTTL)) {
		return CursorPosition{}, ErrCursorInvalid
	}
	return position, nil
}

func validPosition(position CursorPosition) bool {
	if !validID(position.AccountID) || position.Limit < 1 || position.Limit > 50 || position.Ceiling < 0 || position.LastAt.IsZero() || position.ExpiresAt.IsZero() {
		return false
	}
	if position.IdentityID != "" && (position.Scope != CursorOwn && position.Scope != CursorAuthor || !validID(position.IdentityID)) {
		return false
	}
	switch position.Scope {
	case CursorTags:
		key, err := base64.RawURLEncoding.Strict().DecodeString(position.SearchKey)
		return err == nil && len(key) == 32 && position.FilterRevision >= 0 && (position.ChannelID == "" || validID(position.ChannelID)) && position.LastOrdinal > 0 && position.LastOrdinal <= position.Ceiling && position.LastID == "" && position.SearchGroups == "" && position.SearchGroup == 0 && position.SearchRank == 0
	case CursorSearch:
		return validSearchPosition(position)
	case CursorCommentSearch:
		key, err := base64.RawURLEncoding.Strict().DecodeString(position.SearchKey)
		return err == nil && len(key) == 32 && (position.ChannelID == "" || validID(position.ChannelID)) &&
			position.FilterRevision >= 0 && position.Ceiling == 0 && position.LastOrdinal == 0 &&
			position.LastID != "" && validID(position.LastID) && position.SearchRank >= 1 && position.SearchRank <= 3 &&
			len(position.SearchFilters) <= 64 && position.CommentCeiling != nil && !position.CommentCeiling.IsZero() &&
			position.SearchGroups == "" && position.SearchGroup == 0 && position.SearchMode == "" &&
			position.SearchRequestMode == "" && position.SearchBinding == "" && position.SearchScore == 0 &&
			position.SearchLastID == "" && position.SearchRankBinding == "" && position.SearchRevision == 0 &&
			position.UserSearchName == ""
	case CursorUserSearch:
		key, err := base64.RawURLEncoding.Strict().DecodeString(position.SearchKey)
		return err == nil && len(key) == 32 && position.ChannelID == "" && position.FilterRevision >= 0 &&
			position.Ceiling == 0 && position.LastOrdinal == 0 && position.LastID != "" && validID(position.LastID) &&
			position.UserSearchName != "" && len(position.UserSearchName) <= 2048 &&
			position.SearchRank >= 1 && position.SearchRank <= 3 && position.SearchGroups == "" && position.SearchGroup == 0 &&
			position.SearchMode == "" && position.SearchRequestMode == "" && position.SearchBinding == "" &&
			position.SearchScore == 0 && position.SearchLastID == "" && position.SearchRankBinding == "" &&
			position.SearchFilters == "" && position.SearchRevision == 0
	case CursorFeed, CursorFeedWindow:
		return (position.ChannelID == "" || validID(position.ChannelID)) && position.FilterRevision >= 0 && position.LastOrdinal > 0 && position.LastOrdinal <= position.Ceiling && position.LastID == ""
	case CursorChannel:
		return validID(position.ChannelID) && position.LastOrdinal > 0 && position.LastOrdinal <= position.Ceiling && position.LastID == ""
	case CursorAuthor:
		return validID(position.IdentityID) && position.ChannelID == "" && position.LastOrdinal > 0 && position.LastOrdinal <= position.Ceiling && position.LastID == ""
	case CursorOwn, CursorLiked, CursorFavorites, CursorReposts:
		return position.ChannelID == "" && position.LastOrdinal > 0 && position.LastOrdinal <= position.Ceiling && position.LastID == ""
	case CursorTask:
		return position.ChannelID == "" && position.LastOrdinal == 0 && validID(position.LastID)
	default:
		return false
	}
}

func validSearchPosition(position CursorPosition) bool {
	if position.FilterRevision < 0 || position.SearchRevision < 0 || position.LastOrdinal < 1 || position.LastOrdinal > position.Ceiling ||
		position.LastID != "" || position.SearchRank < 0 || position.SearchRank > 3 || len(position.SearchFilters) > 64 {
		return false
	}
	hybrid := position.SearchMode == "hybrid" || position.SearchMode == "trgm_fallback"
	if position.SearchMode != "" {
		if position.SearchMode != "hybrid" && position.SearchMode != "lexical_only" && position.SearchMode != "lexical_fallback" && position.SearchMode != "trgm_fallback" {
			return false
		}
		if position.SearchRequestMode != "hybrid" && position.SearchRequestMode != "lexical" {
			return false
		}
		if position.SearchBinding == "" || len(position.SearchBinding) > 64 {
			return false
		}
		if hybrid && (position.SearchLastID == "" || !validID(position.SearchLastID) || position.SearchScore < 0) {
			return false
		}
		if !hybrid && (position.SearchLastID != "" || position.SearchRankBinding != "") {
			return false
		}
		if position.SearchRankBinding != "" && len(position.SearchRankBinding) > 64 {
			return false
		}
	}
	digest, err := base64.RawURLEncoding.Strict().DecodeString(position.SearchKey)
	if err != nil || len(digest) != 32 {
		return false
	}
	groups := strings.Split(position.SearchGroups, ",")
	if len(groups) > channels.CatalogSize || position.SearchGroup < 1 || position.SearchGroup > len(groups) ||
		position.ChannelID != "" && (len(groups) != 1 || groups[0] != position.ChannelID) {
		return false
	}
	seen := make(map[string]bool, len(groups))
	for _, group := range groups {
		if !validID(group) || seen[group] {
			return false
		}
		seen[group] = true
	}
	return true
}
