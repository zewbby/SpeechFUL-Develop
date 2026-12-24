package searchrelevance

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

// unicodeLower is the full Unicode lowercase mapping (including context-sensitive
// final sigma and U+0130's multi-code-point mapping), matching the SQL
// lower(... COLLATE pg_catalog."und-x-icu") used by migration 0060.
var unicodeLower = cases.Lower(language.Und)

// NormalizeText applies Unicode NFC normalization, trims edges, collapses all
// whitespace runs to one ASCII space and case-folds using Unicode lower.
// The SQL trigger in migration 0060 mirrors this sequence for document input.
func NormalizeText(s string) string {
	s = norm.NFC.String(s)
	s = strings.TrimSpace(s)
	s = strings.Join(strings.Fields(s), " ")
	return unicodeLower.String(s)
}

// NormalizeQuery is the canonical form used for embedding and cache keys.
func NormalizeQuery(s string) string { return NormalizeText(s) }

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		n := NormalizeText(tag)
		if n != "" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// CanonicalDocument returns the exact text sent to the embedding model and the
// content hash bound to vectors. Input format is "title\ntags\nbody", where
// tags are normalized, sorted and comma-joined, then the whole text is
// truncated by Unicode code points (never bytes). The format version is part
// of the hash so a version bump invalidates every old vector.
func CanonicalDocument(title, body string, tags []string, formatVersion string, maxCodePoints int) (text, hash string) {
	if formatVersion == "" {
		formatVersion = DefaultFormatVersion
	}
	if maxCodePoints <= 0 {
		maxCodePoints = 2000
	}
	normTags := normalizeTags(tags)
	text = NormalizeText(title) + "\n" + strings.Join(normTags, ",") + "\n" + NormalizeText(body)
	if utf8.RuneCountInString(text) > maxCodePoints {
		runes := []rune(text)
		text = string(runes[:maxCodePoints])
	}
	sum := sha256.Sum256([]byte(formatVersion + "\x1f" + text))
	return text, hex.EncodeToString(sum[:])
}

// ContentHash returns only the canonical content hash for the given input.
func ContentHash(title, body string, tags []string, formatVersion string, maxCodePoints int) string {
	_, hash := CanonicalDocument(title, body, tags, formatVersion, maxCodePoints)
	return hash
}

// QueryCacheKey returns emb:v1:{model}:{dim}:{namespace}:{sha256(normalized_query)}.
func QueryCacheKey(model string, dim int, namespace, normalizedQuery string) string {
	sum := sha256.Sum256([]byte(normalizedQuery))
	return "emb:v1:" + model + ":" + itoa(dim) + ":" + namespace + ":" + hex.EncodeToString(sum[:])
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
