package searchrelevance

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func recallTermSet(terms []Expansion) map[string]bool {
	out := make(map[string]bool, len(terms))
	for _, t := range terms {
		out[t.Term] = true
	}
	return out
}

func TestPhase2Round3MultiMatchRecallTermsAndFullDictionaryCoverage(t *testing.T) {
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"求购台灯", []string{"台灯"}},
		{"求购高数", []string{"高数", "高等数学"}},
		{"高数 教材", []string{"高数", "教材"}},
		{"求购 高数 教材", []string{"高数", "教材"}},
	} {
		a := AnalyzeQuery(tc.query, dict, cfg, now)
		terms := recallTermSet(a.RecallTerms)
		for _, want := range tc.want {
			if !terms[want] {
				t.Fatalf("query %q recall terms missing %q: %v", tc.query, want, a.RecallTerms)
			}
		}
		if len(a.RecallTerms) > cfg.MaxExpansions*2 {
			t.Fatalf("query %q unbounded recall terms: %d", tc.query, len(a.RecallTerms))
		}
	}

	// Intent-prefixed and multi-content full dictionary queries keep
	// supplements alive even when semantic returns a dense set; candidate
	// strength filtering happens in phase2SupplementCandidates (shared with
	// production) rather than by suppressing the whole query.
	sem := []SemanticCandidate{{PostID: "s1"}, {PostID: "s2"}, {PostID: "s3"}}
	supp := []LiteralCandidate{{PostID: "new", Supplement: true}}
	for _, q := range []string{"求购台灯", "求购高数", "高数 教材"} {
		a := AnalyzeQuery(q, dict, cfg, now)
		if !dictionaryMatchesCoverQuery(a) {
			t.Fatalf("dictionary query %q coverage mismatch: matches=%v", q, a.DictionaryMatches)
		}
		if got := FilterPhase2SupplementCandidates(supp, sem, a); len(got) != 1 {
			t.Fatalf("full dictionary query %q suppressed supplement: %+v", q, got)
		}
	}
	intent := AnalyzeQuery("求购台灯", dict, cfg, now)
	if nonIntentDictionaryMatchCount(intent) != 1 {
		t.Fatalf("intent+content count = %d want 1", nonIntentDictionaryMatchCount(intent))
	}
	multi := AnalyzeQuery("高数 教材", dict, cfg, now)
	if !MultiContentFullDictionaryQuery(multi) || nonIntentDictionaryMatchCount(multi) != 2 {
		t.Fatalf("multi-content dictionary query mismatch: matches=%v", multi.DictionaryMatches)
	}
	// A query with uncovered non-dictionary content remains filtered when
	// semantic is dense.
	partial := AnalyzeQuery("单车防盗锁出售", dict, cfg, now)
	if got := FilterPhase2SupplementCandidates(supp, sem, partial); len(got) != 0 {
		t.Fatalf("partial dictionary query kept supplement unexpectedly: %+v", got)
	}
}

func TestPhase2Round3SuggestionBoundedTo100Runes(t *testing.T) {
	dict := DefaultDictionary()
	long := strings.Repeat("长", 128)
	custom := BuildDictionary("db-test", []DictionaryEntry{{
		ID: "long_suggestion", Standard: long, Pinyin: []string{"changcisuggestion"}, Enabled: true, Version: 1,
	}})
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	a := AnalyzeQuery("changcisuggestion", custom, cfg, now)
	if a.Suggestion == "" {
		t.Fatalf("expected suggestion from long dictionary term: %+v", a)
	}
	if n := utf8.RuneCountInString(a.Suggestion); n > 100 {
		t.Fatalf("suggestion length = %d > 100: %q", n, a.Suggestion)
	}
	if !strings.ContainsRune(a.Suggestion, '…') {
		t.Fatalf("expected ellipsis truncation marker: %q", a.Suggestion)
	}
	// Default dictionary is unaffected and still bounded.
	for _, q := range []string{"台登", "打映", "gaoshu fuxi"} {
		got := AnalyzeQuery(q, dict, cfg, now)
		if utf8.RuneCountInString(got.Suggestion) > 100 {
			t.Fatalf("suggestion %q exceeds bound: %q", q, got.Suggestion)
		}
	}
}

func TestPhase2Round3OfflinePinyinInitialsRecall(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	docs := []EvalDocument{{
		PostID: "p-initials", ChannelID: "c1", Title: "宿舍台灯", Body: "宿舍护眼台灯三档调光",
		Tags: []string{"宿舍", "台灯"}, AuthorID: "a1", PublishedAt: now, Ordinal: 1,
	}}
	cfg := Config{
		Enabled: true, EmbeddingClient: "mock", EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		MaxCosineDistance: 0.45, UnderstandingEnabled: true, DictionaryEnabled: true,
		RerankEnabled: true, RerankClient: "local", DiversityEnabled: true,
	}.Effective()
	client := NewMockEmbeddingClient("mock-model", 16)
	cache := NewEvalEmbeddingCache(client, cfg)
	idx := buildPhase2EvalIndex(docs)
	if !strings.Contains(idx.pinyinInitials["p-initials"], "sstd") {
		t.Fatalf("eval index initials missing sstd: %q", idx.pinyinInitials["p-initials"])
	}
	for _, kw := range []string{"sstd", "sushe taideng"} {
		res, err := Phase2Offline(context.Background(), docs, idx, kw, "", cache, cfg, DefaultDictionary(), NewLocalReranker(cfg.RerankModel), now)
		if err != nil {
			t.Fatal(err)
		}
		if res.Analysis.Route == RouteGarbage || !res.Analysis.SemanticEnabled {
			t.Fatalf("query %q misrouted: %+v", kw, res.Analysis)
		}
		found := false
		for _, id := range res.IDs {
			if id == "p-initials" {
				found = true
			}
		}
		if !found {
			t.Fatalf("query %q did not recall initials document: %+v tokens=%v", kw, res.IDs, res.Analysis.PinyinTokens)
		}
	}
	// Full pinyin and initials queries reach the same target set.
	full, err := Phase2Offline(context.Background(), docs, idx, "sushe taideng", "", cache, cfg, DefaultDictionary(), NewLocalReranker(cfg.RerankModel), now)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := Phase2Offline(context.Background(), docs, idx, "sstd", "", cache, cfg, DefaultDictionary(), NewLocalReranker(cfg.RerankModel), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.IDs) != len(initial.IDs) || len(initial.IDs) == 0 || full.IDs[0] != initial.IDs[0] {
		t.Fatalf("initials/full recall divergence: full=%v initials=%v", full.IDs, initial.IDs)
	}
}

func TestPhase2Round3InitialsAssetLoadsAndIsFrozen(t *testing.T) {
	assets, err := LoadEvalAssets("../../testdata/search-eval-initials-v1")
	if err != nil {
		t.Fatal(err)
	}
	if assets.Manifest.Version != "search-eval-initials-v1" || len(assets.Corpus) != 131 || len(assets.Queries) != 20 || len(assets.Qrels) != 80 {
		t.Fatalf("unexpected initials asset: %+v docs=%d queries=%d qrels=%d", assets.Manifest, len(assets.Corpus), len(assets.Queries), len(assets.Qrels))
	}
	cal, hold := 0, 0
	for _, q := range assets.Queries {
		if q.Category != "typo_pinyin" || q.Split == "" {
			t.Fatalf("invalid initials query: %+v", q)
		}
		if q.Split == "calibration" {
			cal++
		} else {
			hold++
		}
	}
	if cal != 10 || hold != 10 {
		t.Fatalf("initials split counts cal=%d hold=%d", cal, hold)
	}
}
