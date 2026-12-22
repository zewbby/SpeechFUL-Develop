package searchrelevance

import (
	"strings"
	"unicode"
)

const DefaultSnippetRunes = 120

// Explanation is the optional per-result match explanation returned to
// clients. It never contains internal route ranks or fused scores.
type Explanation struct {
	MatchedFields []string `json:"matchedFields,omitempty"`
	Snippet       string   `json:"snippet,omitempty"`
	Semantic      bool     `json:"semantic,omitempty"`
}

// BuildExplanation derives match fields and a bounded body snippet from
// currently visible content. Literal matches use case-insensitive literal
// substring checks consistent with the literal route. A semantic-only hit is
// marked Semantic=true without fabricating a literal highlight.
func BuildExplanation(title, body string, tags []string, keyword string, semantic bool, maxRunes int) *Explanation {
	if maxRunes <= 0 {
		maxRunes = DefaultSnippetRunes
	}
	needle := NormalizeQuery(keyword)
	ex := &Explanation{Semantic: semantic}
	titleNorm := NormalizeQuery(title)
	bodyNorm := NormalizeQuery(body)
	if needle != "" && strings.Contains(titleNorm, needle) {
		ex.MatchedFields = append(ex.MatchedFields, "title")
	}
	for _, tag := range tags {
		if needle != "" && strings.Contains(NormalizeQuery(tag), needle) {
			ex.MatchedFields = append(ex.MatchedFields, "tags")
			break
		}
	}
	if needle != "" && strings.Contains(bodyNorm, needle) {
		ex.MatchedFields = append(ex.MatchedFields, "body")
	}
	if len(ex.MatchedFields) > 0 {
		ex.Snippet = Snippet(body, keyword, maxRunes)
	} else if semantic {
		ex.Snippet = excerpt(body, maxRunes)
	}
	if len(ex.MatchedFields) == 0 && ex.Snippet == "" && !ex.Semantic {
		return nil
	}
	return ex
}

// Snippet returns a sanitized context window around the first literal match
// in body, bounded by Unicode code points. Control characters are replaced by
// spaces; the caller JSON-encodes the string, so no raw HTML is emitted.
func Snippet(body, keyword string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = DefaultSnippetRunes
	}
	clean := sanitizeText(body)
	if clean == "" {
		return ""
	}
	needle := NormalizeQuery(keyword)
	if needle == "" {
		return truncateRunes(clean, maxRunes)
	}
	// Find on normalized text; fall back to a simple case-insensitive search.
	lowerClean := strings.ToLower(clean)
	idx := strings.Index(lowerClean, needle)
	if idx < 0 {
		// Unicode lower can change byte length; search rune-wise as a fallback.
		if r := runeIndexFold(clean, needle); r >= 0 {
			return windowRunes([]rune(clean), r, len([]rune(needle)), maxRunes)
		}
		return truncateRunes(clean, maxRunes)
	}
	runes := []rune(clean)
	bytePrefix := clean[:idx]
	startRune := len([]rune(bytePrefix))
	needleRunes := len([]rune(needle))
	if needleRunes == 0 {
		needleRunes = 1
	}
	return windowRunes(runes, startRune, needleRunes, maxRunes)
}

func runeIndexFold(haystack, needle string) int {
	h := []rune(strings.ToLower(haystack))
	n := []rune(needle)
	if len(n) == 0 || len(n) > len(h) {
		return -1
	}
	for i := 0; i+len(n) <= len(h); i++ {
		match := true
		for j := range n {
			if h[i+j] != n[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func windowRunes(runes []rune, matchStart, matchLen, maxRunes int) string {
	if matchLen < 1 {
		matchLen = 1
	}
	if matchStart < 0 {
		matchStart = 0
	}
	if matchStart > len(runes) {
		matchStart = len(runes)
	}
	// Keep the match visible while centering a bounded window.
	contextBudget := maxRunes - matchLen
	if contextBudget < 0 {
		contextBudget = 0
	}
	before := contextBudget / 3
	after := contextBudget - before
	start := matchStart - before
	if start < 0 {
		start = 0
	}
	end := matchStart + matchLen + after
	if end > len(runes) {
		end = len(runes)
	}
	if end-start > maxRunes {
		end = start + maxRunes
	}
	text := string(runes[start:end])
	if start > 0 {
		text = "…" + text
	}
	if end < len(runes) {
		text += "…"
	}
	return text
}

func excerpt(body string, maxRunes int) string {
	clean := sanitizeText(body)
	if clean == "" {
		return ""
	}
	return truncateRunes(clean, maxRunes)
}

func sanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\uFEFF' || r == '\u200B' {
			continue
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}
