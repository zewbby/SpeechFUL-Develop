package authprivacy

import (
	"context"
	"testing"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

// TestHybridContentHashParityPostgres proves the SQL trigger hash and the Go
// canonical document hash agree on Unicode, whitespace, tag-order and
// code-point truncation edge cases. A mismatch would make every worker task
// stale and cancel itself.
func TestHybridContentHashParityPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := searchrelevance.Config{Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16}
	enableSearchLab(t, l, cfg, nil)
	cases := []struct {
		name          string
		title, body   string
		tags          []string
		maxCodePoints int
	}{
		{"ascii_whitespace", "  Hello\tWorld \n", "BODY\r\n text\t", []string{"TagB", " tagA "}, 2000},
		{"fullwidth_space", "标题　空格", "正文　全角\u3000空白", []string{"标签B", "标签A"}, 2000},
		{"unicode_decomposed", "Cafe\u0301", "e\u0301", nil, 2000},
		{"emoji_truncation", "😀😀😀😀😀", "中文😀", nil, 3},
		{"case_and_tags", "MiXeD Case", "Body TEXT", []string{"Zeta", "alpha", "BETA"}, 2000},
		{"empty_tags", "Title", "Body", nil, 2000},
		{"leading_trailing_unicode_space", "\u00a0标题\u00a0", "\u3000正文\u3000", []string{"\u00a0标签\u00a0"}, 2000},
		{"turkish_dotted_I", "\u0130STANBUL", "\u0130", []string{"\u0130tag"}, 2000},
		{"greek_final_sigma", "\u039f\u03a3", "\u0391\u03a3 \u03a3\u03a4\u039f\u03a3", []string{"\u03a3"}, 2000},
		{"german_sharp_s", "Ma\u00df", "GRO\u00df", nil, 2000},

	}
	for _, tc := range cases {
		var sqlHash string
		if err := l.cp.QueryRow(ctx, `SELECT c_posts.post_search_content_hash($1,$2,$3::text[],'v1',$4)`,
			tc.title, tc.body, tc.tags, tc.maxCodePoints).Scan(&sqlHash); err != nil {
			t.Fatalf("%s: SQL hash failed: %v", tc.name, err)
		}
		goHash := searchrelevance.ContentHash(tc.title, tc.body, tc.tags, "v1", tc.maxCodePoints)
		if sqlHash != goHash {
			t.Fatalf("%s: hash mismatch sql=%s go=%s", tc.name, sqlHash, goHash)
		}
	}
}

func TestHybridIdentifierKeywordNarrow(t *testing.T) {
	for keyword, want := range map[string]bool{
		"hello": false, "student": false, "abc": false, "a": false,
		"abc123": true, "HN-2026-0001": true, "2026": true, "ABC": true, "A1": true,
		"自习": false, "Lab研究": false, "": false,
	} {
		if got := isIdentifierKeyword(keyword); got != want {
			t.Fatalf("isIdentifierKeyword(%q)=%v want %v", keyword, got, want)
		}
	}
}
