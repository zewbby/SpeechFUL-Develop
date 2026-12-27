package searchrelevance

import (
	"testing"
	"time"
)

func TestPhase2Round4MultiContentGroupCoverageOffline(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	cfg := Config{
		Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true,
		RerankEnabled: true, RerankClient: "local",
	}.Effective()
	docs := []EvalDocument{
		{
			PostID: "target", ChannelID: "c1", Title: "高等数学 教材",
			Body: "九成新，无笔记", Tags: []string{"教材"}, AuthorID: "a1", PublishedAt: now, Ordinal: 1,
		},
		{
			PostID: "weak_math", ChannelID: "c1", Title: "高数笔记",
			Body: "只讲高数，九成新", Tags: []string{"学习"}, AuthorID: "a1", PublishedAt: now, Ordinal: 2,
		},
		{
			PostID: "weak_textbook", ChannelID: "c1", Title: "教材九成新",
			Body: "只卖课本，全新", Tags: []string{"教材"}, AuthorID: "a1", PublishedAt: now, Ordinal: 3,
		},
		{
			PostID: "weak_aliases", ChannelID: "c1", Title: "高数 高等数学 微积分",
			Body: "九成新，无笔记", Tags: []string{"学习"}, AuthorID: "a1", PublishedAt: now, Ordinal: 4,
		},
	}
	idx := buildPhase2EvalIndex(docs)
	denseSem := []SemanticCandidate{
		{PostID: "sem1"}, {PostID: "sem2"}, {PostID: "sem3"},
	}

	for _, query := range []string{"高数 教材", "求购 高数 教材"} {
		analysis := AnalyzeQuery(query, DefaultDictionary(), cfg, now)
		if !MultiContentFullDictionaryQuery(analysis) {
			t.Fatalf("query %q not recognized as multi-content full dictionary: matches=%v recall=%v", query, analysis.DictionaryMatches, analysis.RecallTerms)
		}
		groups := ContentRecallGroups(analysis)
		if len(groups) != 2 {
			t.Fatalf("query %q content groups = %d want 2: %+v", query, len(groups), groups)
		}
		main, mainSeen := phase2MainLiteralCandidates(docs, idx, analysis, cfg)
		if len(main) != 0 {
			t.Fatalf("query %q main literal unexpectedly matched: %+v", query, main)
		}
		supp := phase2SupplementCandidates(docs, idx, analysis, cfg, mainSeen)
		foundTarget := false
		for _, c := range supp {
			switch c.PostID {
			case "target":
				foundTarget = true
			case "weak_math", "weak_textbook", "weak_aliases":
				t.Fatalf("query %q admitted single-group weak supplement %s", query, c.PostID)
			}
		}
		if !foundTarget {
			t.Fatalf("query %q failed to recall target supplement: supp=%+v recall=%+v", query, supp, analysis.RecallTerms)
		}
		filtered := FilterPhase2SupplementCandidates(supp, denseSem, analysis)
		keptTarget := false
		for _, c := range filtered {
			if c.PostID == "target" {
				keptTarget = true
			}
			if c.PostID == "weak_math" || c.PostID == "weak_textbook" || c.PostID == "weak_aliases" {
				t.Fatalf("query %q dense semantic retained weak supplement %s", query, c.PostID)
			}
		}
		if !keptTarget {
			t.Fatalf("query %q dense semantic dropped group-covered target: %+v", query, filtered)
		}
		// Defense in depth: even a manually supplied single-group candidate
		// carrying visible content is rejected when semantic is dense.
		manualWeak := LiteralCandidate{PostID: "manual_weak", Title: "高数", Body: "九成新", Tags: []string{"学习"}, Supplement: true}
		if got := FilterPhase2SupplementCandidates([]LiteralCandidate{manualWeak}, denseSem, analysis); len(got) != 0 {
			t.Fatalf("query %q dense semantic retained manually injected weak supplement: %+v", query, got)
		}
	}
}
