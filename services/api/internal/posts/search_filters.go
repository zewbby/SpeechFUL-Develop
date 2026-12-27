package posts

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxSearchFilterTags  = 5
	SearchReasonTitle    = "title"
	SearchReasonTags     = "tags"
	SearchReasonBody     = "body"
	SearchReasonOCR      = "ocr"
	SearchReasonSemantic = "semantic"
)

// SearchFilters is the optional phase-three structured filter extension.
// Prices and post statuses are intentionally absent: the current data model
// has no such fields and product confirmation is required before adding them.
type SearchFilters struct {
	PublishedAfter  *time.Time `json:"publishedAfter,omitempty"`
	PublishedBefore *time.Time `json:"publishedBefore,omitempty"`
	Tags            []string   `json:"tags,omitempty"`
	HasImages       *bool      `json:"hasImages,omitempty"`
}

// Empty reports whether no filter criterion is active.
func (f SearchFilters) Empty() bool {
	return f.PublishedAfter == nil && f.PublishedBefore == nil && len(f.Tags) == 0 && f.HasImages == nil
}

// Normalize returns a canonical copy with UTC timestamps, normalized tag
// spelling and deterministic ordering. It does not mutate the receiver.
func (f SearchFilters) Normalize() (SearchFilters, error) {
	out := SearchFilters{HasImages: f.HasImages}
	if f.PublishedAfter != nil {
		t := f.PublishedAfter.UTC()
		out.PublishedAfter = &t
	}
	if f.PublishedBefore != nil {
		t := f.PublishedBefore.UTC()
		out.PublishedBefore = &t
	}
	if out.PublishedAfter != nil && out.PublishedAfter.IsZero() || out.PublishedBefore != nil && out.PublishedBefore.IsZero() {
		return SearchFilters{}, ErrInvalidIntent
	}
	if out.PublishedAfter != nil && out.PublishedBefore != nil && out.PublishedAfter.After(*out.PublishedBefore) {
		return SearchFilters{}, ErrInvalidIntent
	}
	if len(f.Tags) > MaxSearchFilterTags {
		return SearchFilters{}, ErrInvalidIntent
	}
	if len(f.Tags) > 0 {
		seen := make(map[string]bool, len(f.Tags))
		out.Tags = make([]string, 0, len(f.Tags))
		for _, raw := range f.Tags {
			tag, err := NormalizeTag(raw)
			if err != nil {
				return SearchFilters{}, ErrInvalidIntent
			}
			key := strings.ToLower(tag)
			if seen[key] {
				return SearchFilters{}, ErrInvalidIntent
			}
			seen[key] = true
			out.Tags = append(out.Tags, key)
		}
	}
	return out, nil
}

// CanonicalString produces a stable, bounded representation of active filter
// criteria. It is only used to bind cursors; it must never contain raw query
// keywords or user identifiers.
func (f SearchFilters) CanonicalString() string {
	if f.Empty() {
		return ""
	}
	var b strings.Builder
	b.WriteString("f1")
	if f.PublishedAfter != nil {
		b.WriteString("|after=")
		b.WriteString(f.PublishedAfter.UTC().Format(time.RFC3339Nano))
	}
	if f.PublishedBefore != nil {
		b.WriteString("|before=")
		b.WriteString(f.PublishedBefore.UTC().Format(time.RFC3339Nano))
	}
	if f.HasImages != nil {
		if *f.HasImages {
			b.WriteString("|images=1")
		} else {
			b.WriteString("|images=0")
		}
	}
	if len(f.Tags) > 0 {
		b.WriteString("|tags=")
		for i, tag := range f.Tags {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(strings.ToLower(tag))
		}
	}
	return b.String()
}

// BindingKey returns the compact digest stored in an encrypted cursor. Empty
// filters return the empty string so legacy cursors remain byte-format
// compatible.
func (f SearchFilters) BindingKey() string {
	canonical := f.CanonicalString()
	if canonical == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

// SearchFacetValue is one optional facet bucket.
type SearchFacetValue struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// SearchHasImagesFacet holds the optional has-images facet counts.
type SearchHasImagesFacet struct {
	With    int64 `json:"with"`
	Without int64 `json:"without"`
}

// SearchFacets is the optional facet response extension. It is populated only
// when the request opts in (includeFacets) and phase-three facets are enabled.
type SearchFacets struct {
	Total     int64                 `json:"total"`
	Tags      []SearchFacetValue    `json:"tags,omitempty"`
	HasImages *SearchHasImagesFacet `json:"hasImages,omitempty"`
}

// ValidSearchReason reports whether a public explanation reason label is
// allowed. It contains only client-safe labels, never internal scores.
func ValidSearchReason(reason string) bool {
	switch reason {
	case SearchReasonTitle, SearchReasonTags, SearchReasonBody, SearchReasonOCR, SearchReasonSemantic:
		return true
	}
	return false
}

// ValidSnippetSource reports whether an explanation snippet source is allowed.
func ValidSnippetSource(source string) bool {
	return source == "" || ValidSearchReason(source)
}

// ValidFilterTagValue checks a facet tag value parsed from a query result.
func ValidFilterTagValue(value string) bool {
	if value == "" || utf8.RuneCountInString(value) > MaxTagLength {
		return false
	}
	_, err := NormalizeTag(value)
	return err == nil
}

// MismatchReasons reports which active filter criteria a post fails for admin
// diagnostics. It returns nil when the post satisfies all active filters.
func (f SearchFilters) MismatchReasons(publishedAt time.Time, tags []string, hasImages bool) []string {
	if f.Empty() {
		return nil
	}
	var reasons []string
	if f.PublishedAfter != nil && publishedAt.Before(*f.PublishedAfter) {
		reasons = append(reasons, "published_after")
	}
	if f.PublishedBefore != nil && publishedAt.After(*f.PublishedBefore) {
		reasons = append(reasons, "published_before")
	}
	if f.HasImages != nil && *f.HasImages != hasImages {
		reasons = append(reasons, "has_images")
	}
	if len(f.Tags) > 0 {
		have := make(map[string]bool, len(tags))
		for _, tag := range tags {
			have[strings.ToLower(tag)] = true
		}
		for _, tag := range f.Tags {
			if !have[strings.ToLower(tag)] {
				reasons = append(reasons, "tags")
				break
			}
		}
	}
	return reasons
}
