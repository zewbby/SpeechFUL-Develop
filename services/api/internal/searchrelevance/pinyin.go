package searchrelevance

import (
	"strings"
	"unicode"
)

// PinyinFull converts Han characters to concatenated tone-less pinyin
// syllables and keeps ASCII letters/digits. Characters outside the static
// table fall back to their original rune so unknown text never disappears.
func PinyinFull(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 0x4E00 && r <= 0x9FFF:
			if py, ok := pinyinCharMap[r]; ok {
				b.WriteString(py)
			} else {
				b.WriteRune(r)
			}
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// PinyinInitials returns first letters of each Han syllable plus ASCII
// letters/digits, used as the initials search field.
func PinyinInitials(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 0x4E00 && r <= 0x9FFF:
			if py, ok := pinyinCharMap[r]; ok && py != "" {
				b.WriteByte(py[0])
			}
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SimplifyChinese folds traditional characters to simplified ones using the
// static OpenCC-derived single-character table. Unknown characters stay as-is.
func SimplifyChinese(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if simple, ok := traditionalToSimplified[r]; ok {
			b.WriteRune(simple)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsASCIILetters reports whether s contains only ASCII letters (used to
// detect pinyin/Latin queries).
func IsASCIILetters(s string) bool {
	has := false
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			has = true
			continue
		}
		if unicode.IsSpace(r) || r == '\'' || r == '-' {
			continue
		}
		return false
	}
	return has
}
