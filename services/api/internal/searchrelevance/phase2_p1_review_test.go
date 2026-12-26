package searchrelevance

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhase2GarbageRouteExplicitNoiseOnly(t *testing.T) {
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, q := range []string{"学", "手电", "线性代数", "python", "C语言", "b站", "不存在的乱码词甲乙丙", "图书馆"} {
		got := AnalyzeQuery(q, dict, cfg, now)
		if got.Route == RouteGarbage || !got.SemanticEnabled || !got.RerankAllowed {
			t.Fatalf("legitimate query %q must not be garbage: %+v", q, got)
		}
	}
	for _, q := range []string{"!!!???...", "~~~^^^&&&", "😀😀😀😀", "asdfghjkl qwerty", "pppppppp", "mmmmnnnn", "abcabcabcabc", "lorem ipsum dolor", "null null null", "jkl;jkl;", "qqqwwwweee"} {
		got := AnalyzeQuery(q, dict, cfg, now)
		if got.Route != RouteGarbage || got.SemanticEnabled || got.RerankAllowed || len(got.Expansions) != 0 || len(got.RecallTerms) != 0 {
			t.Fatalf("explicit noise %q must be literal-only: %+v", q, got)
		}
	}
}

func TestPhase2StructuredExtractionMisjudgmentEdges(t *testing.T) {
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		q         string
		wantTags  []string
		wantNoIDs bool
	}{
		{"预算1000", []string{"price:max=1000"}, true},
		{"2026考研", nil, true},
		{"价格1000手机", []string{"price:max=1000"}, true},
		{"1000出", []string{"price:max=1000"}, true},
		{"3-4人拼单，预算50元", []string{"price:max=50"}, true},
		{"1000元手机", []string{"price:max=1000"}, true},
	}
	for _, tc := range cases {
		a := AnalyzeQuery(tc.q, dict, cfg, now)
		if tc.wantNoIDs && len(a.Structured.Identifiers) != 0 {
			t.Fatalf("%q misclassified identifiers: %v", tc.q, a.Structured.Identifiers)
		}
		if a.Route == RouteIdentifier || !a.SemanticEnabled || !a.RerankAllowed {
			t.Fatalf("%q incorrectly disabled semantic/rerank: %+v", tc.q, a)
		}
		got := map[string]bool{}
		for _, tag := range a.Structured.Tags {
			got[tag] = true
		}
		for _, want := range tc.wantTags {
			if !got[want] {
				t.Fatalf("%q missing tag %s; got %v", tc.q, want, a.Structured.Tags)
			}
		}
		if len(a.Structured.Tags) != len(tc.wantTags) {
			t.Fatalf("%q unexpected tags got=%v want=%v", tc.q, a.Structured.Tags, tc.wantTags)
		}
	}
}

func TestPhase2StatusTextNoConflictingOnSaleAndSold(t *testing.T) {
	cases := map[string][]string{
		"未售出":   {"在售"},
		"未售":    {"在售"},
		"在售":    {"在售"},
		"已售出":   {"已售"},
		"已售":    {"已售"},
		"未解决":   {"未解决"},
		"已解决":   {"已解决"},
		"未售出台灯": {"在售"},
	}
	for text, want := range cases {
		got := StatusTagsFromText(text)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("status %q got=%v want=%v", text, got, want)
		}
	}
}

func TestPhase2SubSwitchesAndDiversityClosedStatusGate(t *testing.T) {
	dict := DefaultDictionary()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	// RerankEnabled alone must not enable structured extraction/routing.
	onlyRerank := Config{Enabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	a := AnalyzeQuery("预算1000 不要二手", dict, onlyRerank, now)
	if len(a.Structured.Tags) != 0 || len(a.Negations) != 0 || a.Route != RouteStandard || !a.RerankAllowed {
		t.Fatalf("rerank-only config leaked understanding: %+v", a)
	}
	// Understanding alone works without dictionary expansions/suggestions.
	onlyUnderstand := Config{Enabled: true, UnderstandingEnabled: true}.Effective()
	b := AnalyzeQuery("预算1000 台登", dict, onlyUnderstand, now)
	if len(b.Structured.Tags) == 0 || len(b.Expansions) != 0 || b.Suggestion != "" || b.RerankAllowed {
		t.Fatalf("understanding-only config coupling: %+v", b)
	}
	// Closed status penalty must not run when DiversityEnabled=false.
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DiversityEnabled: false, ClosedStatusPenalty: 0.5, FreshnessEnabled: false}.Effective()
	cands := []FusedCandidate{
		{PostID: "open", ChannelID: "c", Title: "台灯", FusedScore: 1.0},
		{PostID: "closed", ChannelID: "c", Title: "台灯已售出", FusedScore: 0.9},
	}
	adj, _ := AdjustRanking(append([]FusedCandidate(nil), cands...), AnalyzeQuery("台灯", dict, cfg, now), cfg, now)
	for _, c := range adj {
		if c.PostID == "closed" && c.FinalScore() != 0.9 {
			t.Fatalf("closed penalty applied with diversity disabled: %+v", c)
		}
	}
}

func TestPhase2BidirectionalAliasRecallAndSupplementFilter(t *testing.T) {
	dict := BuildDictionary("db-test", []DictionaryEntry{{
		ID: "custom_math", Standard: "专属高数", Aliases: []string{"专属微积分", "专属数学"}, Enabled: true, Version: 1,
	}})
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"专属高数", "专属微积分"},
		{"专属微积分", "专属高数"},
		{"专属数学", "专属微积分"},
	} {
		a := AnalyzeQuery(tc.query, dict, cfg, now)
		found := false
		for _, rt := range a.RecallTerms {
			if rt.Term == tc.want {
				found = true
			}
		}
		if !found {
			t.Fatalf("query %q recall terms missing sibling alias %q: %v", tc.query, tc.want, a.RecallTerms)
		}
	}
	// Filter drops semantics-duplicate supplements; dense semantic keeps only
	// typo/pinyin or full-dictionary alias queries.
	analysis := AnalyzeQuery("普通查询", DefaultDictionary(), cfg, now)
	supp := []LiteralCandidate{{PostID: "a", Supplement: true}, {PostID: "b", Supplement: true}}
	sem := []SemanticCandidate{{PostID: "a"}, {PostID: "s2"}, {PostID: "s3"}}
	if got := FilterPhase2SupplementCandidates(supp, sem, analysis); len(got) != 0 {
		t.Fatalf("dense semantic did not suppress expansion-only supplements: %+v", got)
	}
	sparse := []SemanticCandidate{{PostID: "a"}}
	if got := FilterPhase2SupplementCandidates(supp, sparse, analysis); len(got) != 1 || got[0].PostID != "b" {
		t.Fatalf("sparse semantic supplement filter: %+v", got)
	}
	aliasAnalysis := AnalyzeQuery("专属微积分", dict, cfg, now)
	if got := FilterPhase2SupplementCandidates([]LiteralCandidate{{PostID: "b", Supplement: true}}, sem, aliasAnalysis); len(got) != 1 {
		t.Fatalf("full-dictionary alias recall suppressed by dense semantic: %+v", got)
	}
	typo := AnalyzeQuery("台登", DefaultDictionary(), cfg, now)
	if got := FilterPhase2SupplementCandidates([]LiteralCandidate{{PostID: "b", Supplement: true}}, sem, typo); len(got) != 1 {
		t.Fatalf("typo supplement suppressed: %+v", got)
	}
}

func TestPhase2FreshnessBucketAnchorAndCursorBinding(t *testing.T) {
	now := time.Date(2026, 1, 10, 10, 15, 0, 0, time.UTC)
	cfg := Config{
		Enabled: true, UnderstandingEnabled: true, DiversityEnabled: true, FreshnessEnabled: true,
		FreshnessHalfLifeHrs: 1, FreshnessMinFactor: 0.01, FreshnessBucketSecs: 3600, FreshnessBucketKey: now.Unix() / 3600,
	}.Effective()
	if anchor := cfg.FreshnessAnchor(now); !anchor.Equal(now.Truncate(time.Hour)) {
		t.Fatalf("freshness anchor = %v want bucket start", anchor)
	}
	cands := []FusedCandidate{{PostID: "a", ChannelID: "c", Title: "台灯", PublishedAt: now.Add(-30 * time.Minute), FusedScore: 1}}
	a := AnalyzeQuery("台灯", DefaultDictionary(), cfg, now)
	first, _ := AdjustRanking(append([]FusedCandidate(nil), cands...), a, cfg, now)
	second, _ := AdjustRanking(append([]FusedCandidate(nil), cands...), a, cfg, now.Add(20*time.Minute))
	if math.Abs(first[0].FinalScore()-second[0].FinalScore()) > 1e-12 {
		t.Fatalf("freshness drifted within bucket: %v vs %v", first[0].FinalScore(), second[0].FinalScore())
	}
	nextBucket := cfg
	nextBucket.FreshnessBucketKey = cfg.FreshnessBucketKey + 1
	third, _ := AdjustRanking(append([]FusedCandidate(nil), cands...), a, nextBucket, now.Add(2*time.Hour))
	if math.Abs(third[0].FinalScore()-first[0].FinalScore()) < 1e-9 {
		t.Fatal("freshness did not change across buckets")
	}
	if cfg.SearchBindingDigest(7) == nextBucket.SearchBindingDigest(7) {
		t.Fatal("freshness bucket key did not alter cursor search binding")
	}
}

func TestPhase2RerankGovernanceCacheBudgetCostAndHalfOpen(t *testing.T) {
	var fail atomic.Int32
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() == 1 {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":0.2},{"index":1,"relevance_score":0.8}]}`))
	}))
	defer server.Close()
	cfg := Config{
		Enabled: true, RerankEnabled: true, RerankClient: "http", RerankEndpoint: server.URL,
		RerankTimeoutMS: 80, RerankGlobalQPS: 1, RerankAccountQPS: 1, RerankMaxInFlight: 1,
		RerankCostPerCall: 0.01, BreakerFailureThreshold: 1, BreakerMinSamples: 1, BreakerOpenSeconds: 60,
	}.Effective()
	metrics := NewMetrics()
	svc, err := NewRerankerService(cfg, nil, metrics)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	svc.budget.SetClock(func() time.Time { return clock })
	svc.breaker.SetClock(func() time.Time { return clock })
	base := RerankRequest{
		Query:      AnalyzeQuery("台灯", DefaultDictionary(), cfg, clock),
		Candidates: []RerankCandidate{{PostID: "a", Title: "a"}, {PostID: "b", Title: "b"}},
		AccountID:  "acct",
	}
	out := svc.Rerank(context.Background(), base)
	if out.Status != RerankStatusOK || out.CacheHit {
		t.Fatalf("first rerank: %+v", out)
	}
	if snap := metrics.Snapshot(); snap.RerankCost < 0.0099 || snap.EstimatedCost < 0.0099 {
		t.Fatalf("rerank cost metric missing: %+v", snap)
	}
	// Cache key includes dictionary fingerprint and analysis fingerprint.
	clock = clock.Add(1100 * time.Millisecond)
	dictChanged := base
	dictChanged.Query.DictionaryVersion = "db-99"
	dictChanged.Query.DictionaryDigest = "different"
	out2 := svc.Rerank(context.Background(), dictChanged)
	if out2.CacheHit || out2.Status != RerankStatusOK {
		t.Fatalf("dictionary change reused stale cache: %+v", out2)
	}
	// Global/account QPS budget rejects the next new miss without calling upstream.
	callsBefore := calls.Load()
	budgetReq := base
	budgetReq.Query = AnalyzeQuery("自行车", DefaultDictionary(), cfg, clock)
	budgetReq.Query.DictionaryVersion = "db-budget"
	out3 := svc.Rerank(context.Background(), budgetReq)
	if out3.Status != RerankStatusBudget || out3.Reason != "rerank_budget" || calls.Load() != callsBefore {
		t.Fatalf("rerank budget not enforced: %+v calls=%d->%d", out3, callsBefore, calls.Load())
	}
	clock = clock.Add(1100 * time.Millisecond)
	// Half-open probe: trip the breaker with one failure, advance past open,
	// then one successful probe closes it.
	fail.Store(1)
	failReq := base
	failReq.Query = AnalyzeQuery("坏请求", DefaultDictionary(), cfg, clock)
	failReq.Query.DictionaryVersion = "db-fail"
	if got := svc.Rerank(context.Background(), failReq); got.Status != RerankStatusError {
		t.Fatalf("error rerank: %+v", got)
	}
	if state := svc.BreakerState(); state != string(BreakerOpen) {
		t.Fatalf("breaker did not open: %s", state)
	}
	clock = clock.Add(2 * time.Minute)
	fail.Store(0)
	probeReq := base
	probeReq.Query = AnalyzeQuery("探针", DefaultDictionary(), cfg, clock)
	probeReq.Query.DictionaryVersion = "db-probe"
	if got := svc.Rerank(context.Background(), probeReq); got.Status != RerankStatusOK {
		t.Fatalf("half-open probe failed: %+v", got)
	}
	if state := svc.BreakerState(); state != string(BreakerClosed) {
		t.Fatalf("breaker did not close after probe: %s", state)
	}
	clock = clock.Add(1100 * time.Millisecond)
	svc.ClearCache()
	callsAfterClear := calls.Load()
	if got := svc.Rerank(context.Background(), base); got.CacheHit || calls.Load() != callsAfterClear+1 {
		t.Fatalf("cache clear did not force upstream call: %+v", got)
	}
}

func TestPhase2EvalAssetLoaderValidatesHashesNormalizationAndIndependentSet(t *testing.T) {
	dir := t.TempDir()
	src := "../../testdata/search-eval-phase2"
	for _, name := range []string{"manifest.json", "corpus.json", "queries.json", "qrels.json"} {
		raw, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadEvalAssets(dir); err != nil {
		t.Fatalf("valid copied assets rejected: %v", err)
	}
	// Tampering with any frozen file must fail hash verification.
	badDir := t.TempDir()
	for _, name := range []string{"manifest.json", "corpus.json", "queries.json", "qrels.json"} {
		raw, _ := os.ReadFile(filepath.Join(src, name))
		_ = os.WriteFile(filepath.Join(badDir, name), raw, 0644)
	}
	rawQueries, _ := os.ReadFile(filepath.Join(badDir, "queries.json"))
	_ = os.WriteFile(filepath.Join(badDir, "queries.json"), append(rawQueries, ' '), 0644)
	if _, err := LoadEvalAssets(badDir); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered asset not rejected: %v", err)
	}
	// Combined frozen asset and independent understanding sample load and pass
	// their structural/hash validations.
	combined, err := LoadEvalAssets("../../testdata/search-eval-combined-v1")
	if err != nil || combined.Manifest.Version != "search-eval-combined-v1" || len(combined.Queries) != 117 {
		t.Fatalf("combined assets: %+v err=%v", combined.Manifest, err)
	}
	ind, err := LoadUnderstandingAssets("../../testdata/search-understanding-independent")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true}
	report := RunUnderstandingEval(ind, DefaultDictionary(), cfg)
	if report.Calibration.Queries != 25 || report.Holdout.Queries != 25 || !report.AllPass {
		t.Fatalf("independent understanding report: %+v", report)
	}
	if report.Holdout.Extraction.F1 >= 1 || report.Holdout.Intent.Accuracy >= 1 {
		t.Fatalf("independent set unexpectedly perfect (self-proof regression): %+v", report.Holdout)
	}
}
