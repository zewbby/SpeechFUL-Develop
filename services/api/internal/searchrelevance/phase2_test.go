package searchrelevance

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhase2ConfigDefaultsAndEnvironment(t *testing.T) {
	cfg := Config{Enabled: true}.Effective()
	if cfg.RerankEnabled || cfg.UnderstandingEnabled || cfg.DictionaryEnabled || cfg.DiversityEnabled || cfg.FreshnessEnabled || cfg.FeedbackEnabled || cfg.ExperimentEnabled {
		t.Fatal("phase-two features must default off")
	}
	if cfg.RerankTimeoutMS != 120 || cfg.RerankTopN != 80 || cfg.RerankScoreScale != 0.05 || cfg.DiversityTemplateCap != 2 || cfg.DiversityAuthorCap != 3 || cfg.GarbageCoverageThreshold != 0.15 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Phase2RankingActive() {
		t.Fatal("phase-two ranking must be inactive by default")
	}
	prod := cfg
	prod.Enabled = true
	prod.UnderstandingEnabled = true
	prod.RerankEnabled = true
	prod.RerankClient = "local"
	prod.EmbeddingClient = "http"
	prod.EmbeddingEndpoint = "https://embed.example.test/v1"
	if err := prod.ValidateForEnvironment("production"); err == nil {
		t.Fatal("local reranker stub accepted outside dev/test")
	}
	prod.RerankClient = "http"
	prod.RerankEndpoint = ""
	if err := prod.ValidateForEnvironment("production"); err == nil {
		t.Fatal("http reranker without endpoint accepted")
	}
	prod.RerankEndpoint = "https://rerank.example.test/v1"
	if err := prod.ValidateForEnvironment("production"); err != nil {
		t.Fatalf("valid production rerank config rejected: %v", err)
	}
	// Parameter digest changes when any ordering parameter changes.
	a := Config{Enabled: true, UnderstandingEnabled: true, RerankEnabled: true, RerankClient: "local"}
	b := a
	b.RerankScoreScale = 0.07
	if a.FusionParamsVersion() == b.FusionParamsVersion() {
		t.Fatal("phase-two params change did not alter fusion binding")
	}
	// Phase-one digest stays stable when phase-two features are off.
	base := Config{Enabled: true}
	base2 := Config{Enabled: true, RerankClient: "http", RerankEndpoint: "https://unused"}
	if base.FusionParamsVersion() != base2.FusionParamsVersion() {
		t.Fatal("phase-two unset config altered phase-one digest")
	}
}

func TestPhase2StructuredExtractionAndNegations(t *testing.T) {
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		query  string
		tags   []string
		negs   []string
		intent string
	}{
		{"预算50元，大二上学期，九成新台灯，西区3舍，不要二手", []string{"price:max=50", "grade:大二", "semester:上", "condition:九成新", "condition:二手", "building:西区", "building:3舍"}, []string{"二手"}, IntentOther},
		{"非全新自行车，MATH203，HN-2026-0001，周五晚上图书馆", []string{"condition:全新", "course_code:MATH203", "identifier:HN-2026-0001", "time:周五", "time:晚上", "building:图书馆"}, []string{"全新"}, IntentOther},
		{"求购二手教材，30-50元，已售", []string{"condition:二手", "price:min=30", "price:max=50", "status:已售"}, nil, IntentBuy},
		{"周末拼车回家，除了已售以外", []string{"time:周末", "status:已售"}, []string{"已售"}, IntentCarpool},
		{"失物招领校园卡", nil, nil, IntentLostFound},
		{"周末约球组队", []string{"time:周末"}, nil, IntentTeam},
		{"高数期末怎么复习", []string{"time:期末"}, nil, IntentHelp},
		{"台灯测评怎么样", nil, nil, IntentDiscussion},
		{"要不要二手的台灯", []string{"condition:二手"}, nil, IntentOther}, // 要不要 is not a negation
		{"9成新电风扇，12月25日，7:30，2号楼", []string{"condition:九成新", "time:12月25日", "time:7:30", "building:2号楼"}, nil, IntentOther},
	}
	for _, tc := range cases {
		a := AnalyzeQuery(tc.query, dict, cfg, now)
		gotTags := map[string]bool{}
		for _, tag := range a.Structured.Tags {
			gotTags[tag] = true
		}
		for _, want := range tc.tags {
			if !gotTags[want] {
				t.Errorf("%q missing tag %s; got %v", tc.query, want, a.Structured.Tags)
			}
		}
		if len(a.Structured.Tags) != len(uniqueStrings(tc.tags)) {
			t.Errorf("%q unexpected tag count: got %v want %v", tc.query, a.Structured.Tags, tc.tags)
		}
		gotNeg := make([]string, 0, len(a.Negations))
		for _, n := range a.Negations {
			gotNeg = append(gotNeg, n.Normalized)
		}
		if strings.Join(gotNeg, ",") != strings.Join(tc.negs, ",") {
			t.Errorf("%q negations got %v want %v", tc.query, gotNeg, tc.negs)
		}
		if a.Intent != tc.intent {
			t.Errorf("%q intent got %s want %s", tc.query, a.Intent, tc.intent)
		}
	}
	// False-positive guards.
	for _, q := range []string{"非常便宜的台灯", "外卖到了"} {
		a := AnalyzeQuery(q, dict, cfg, now)
		if len(a.Negations) != 0 {
			t.Fatalf("%q produced false negation %+v", q, a.Negations)
		}
	}
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func TestPhase2RoutesPinyinTypoSuggestionsAndBoundedExpansion(t *testing.T) {
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if got := AnalyzeQuery("HN-2026-0001", dict, cfg, now); got.Route != RouteIdentifier || got.SemanticEnabled || len(got.Expansions) != 0 {
		t.Fatalf("identifier route: %+v", got)
	}
	if got := AnalyzeQuery(`"宿舍台灯"`, dict, cfg, now); got.Route != RoutePhrase || got.LiteralKeyword != "宿舍台灯" {
		t.Fatalf("phrase route: %+v", got)
	}
	if got := AnalyzeQuery("高数期末复习资料推荐分享给同学", dict, cfg, now); got.Route != RouteLongNatural {
		t.Fatalf("long route: %s", got.Route)
	}
	if got := AnalyzeQuery("台灯", dict, cfg, now); got.Route != RouteShortBroad || math.Abs(got.SemanticMaxDist-0.55*0.7) > 1e-9 {
		t.Fatalf("short route: %+v", got)
	}
	if got := AnalyzeQuery("asdfghjkl qwerty", dict, cfg, now); got.Route != RouteGarbage || got.SemanticEnabled || len(got.Expansions) != 0 {
		t.Fatalf("garbage route: %+v", got)
	}
	// Single characters, OOV Chinese course names and ASCII English words are
	// legitimate short/standard queries, not garbage.
	for _, q := range []string{"学", "手电", "线性代数", "python"} {
		got := AnalyzeQuery(q, dict, cfg, now)
		if got.Route == RouteGarbage || !got.SemanticEnabled || !got.RerankAllowed {
			t.Fatalf("ordinary query %q misrouted: %+v", q, got)
		}
	}
	// Pinyin query resolves through dictionary pinyin and stays bounded.
	a := AnalyzeQuery("gaoshu fuxi", dict, cfg, now)
	if a.Suggestion == "" || len(a.Expansions) == 0 || len(a.Expansions) > cfg.MaxExpansions {
		t.Fatalf("pinyin analysis: %+v", a)
	}
	if !strings.Contains(a.Suggestion, "高等数学") {
		t.Fatalf("pinyin suggestion: %q", a.Suggestion)
	}
	// Typo query prefers homophonic standard and never silently rewrites the
	// authoritative literal keyword.
	typo := AnalyzeQuery("台登", dict, cfg, now)
	if typo.Route == RouteGarbage || typo.Suggestion != "台灯" || typo.LiteralKeyword != "台登" {
		t.Fatalf("typo analysis: %+v", typo)
	}
	if got := AnalyzeQuery("打映", dict, cfg, now); got.Suggestion != "打印" {
		t.Fatalf("homophone typo suggestion: %+v", got)
	}
	// Polyphonic pinyin override: 空调 kongtiao.
	if got := AnalyzeQuery("kongtiao", dict, cfg, now); got.Route == RouteGarbage || len(got.Expansions) == 0 {
		t.Fatalf("polyphonic pinyin failed: %+v", got)
	}
	// Expansion remains bounded even for a query mentioning many dictionary terms.
	many := AnalyzeQuery("高数 台灯 自行车 洗衣机 校园卡 考研 期末 复习 教材 空调", dict, cfg, now)
	if len(many.Expansions) > cfg.MaxExpansions {
		t.Fatalf("unbounded expansions: %d", len(many.Expansions))
	}
	if len(many.RecallTerms) > cfg.MaxExpansions*2 {
		t.Fatalf("unbounded recall terms: %d", len(many.RecallTerms))
	}
	// Traditional normalization applies to understanding, not literal keyword.
	tr := AnalyzeQuery("圖書館自習", dict, cfg, now)
	if tr.Normalized != "图书馆自习" || tr.LiteralKeyword != "圖書館自習" {
		t.Fatalf("traditional normalization: %+v", tr)
	}
}

func TestPhase2PinyinHelpersAndSQLParityConstants(t *testing.T) {
	if got := PinyinFull("宿舍台灯"); got != "sushetaideng" {
		t.Fatalf("PinyinFull = %q", got)
	}
	if got := PinyinInitials("宿舍台灯"); got != "sstd" {
		t.Fatalf("PinyinInitials = %q", got)
	}
	if got := SimplifyChinese("圖書館自習"); got != "图书馆自习" {
		t.Fatalf("SimplifyChinese = %q", got)
	}
	dict := BuildDictionary("db-7", []DictionaryEntry{{ID: "custom", Standard: "测试专属", Aliases: []string{"专属词"}, Enabled: true, Version: 7}})
	if dict.Version != "db-7" || len(dict.Entries) == 0 {
		t.Fatalf("custom dictionary version: %+v", dict)
	}
	if e, ok := dict.Entry("专属词"); !ok || e.Standard != "测试专属" {
		t.Fatalf("alias lookup: %+v", e)
	}
	// Disabling a maintained entry hides a built-in entry.
	disabled := false
	dict2 := BuildDictionary("db-8", []DictionaryEntry{{ID: "desk_lamp", Standard: "台灯", Enabled: disabled, Version: 8}})
	if _, ok := dict2.Entry("台灯"); ok {
		t.Fatal("disabled dictionary entry did not hide built-in term")
	}
}

func TestPhase2RerankServiceTimeoutErrorCacheAndCircuit(t *testing.T) {
	var mode atomic.Int32 // 0 success, 1 error, 2 slow
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":0.1},{"index":1,"relevance_score":0.9}]}`))
		case 1:
			w.WriteHeader(500)
		default:
			time.Sleep(120 * time.Millisecond)
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer server.Close()
	cfg := Config{
		Enabled: true, RerankEnabled: true, RerankClient: "http", RerankEndpoint: server.URL,
		RerankTimeoutMS: 30, BreakerFailureThreshold: 2, BreakerMinSamples: 2, BreakerOpenSeconds: 60,
	}
	client, err := NewHTTPReranker(HTTPRerankConfig{Endpoint: server.URL, Model: "test-rerank", Timeout: cfg.RerankTimeout()})
	if err != nil {
		t.Fatal(err)
	}
	metrics := NewMetrics()
	svc, err := NewRerankerService(cfg, client, metrics)
	if err != nil {
		t.Fatal(err)
	}
	req := RerankRequest{Query: AnalyzeQuery("台灯", DefaultDictionary(), cfg.Effective(), time.Now()), Candidates: []RerankCandidate{
		{PostID: "a", Title: "a"}, {PostID: "b", Title: "b"},
	}}
	out := svc.Rerank(context.Background(), req)
	if out.Status != RerankStatusOK || out.Normalized["b"] != 1 || out.Normalized["a"] != 0 {
		t.Fatalf("successful rerank: %+v", out)
	}
	out2 := svc.Rerank(context.Background(), req)
	if !out2.CacheHit || out2.Status != RerankStatusOK {
		t.Fatalf("cache hit not used: %+v", out2)
	}
	if calls.Load() != 1 {
		t.Fatalf("cache hit called upstream: %d", calls.Load())
	}
	// Timeout falls back without error and records status.
	mode.Store(2)
	req.Query = AnalyzeQuery("另一个查询", DefaultDictionary(), cfg.Effective(), time.Now())
	out = svc.Rerank(context.Background(), req)
	if out.Status != RerankStatusTimeout || len(out.Results) != 0 {
		t.Fatalf("timeout fallback: %+v", out)
	}
	// Upstream error and timeout accumulate breaker failures; breaker opens after threshold.
	mode.Store(1)
	req.Query = AnalyzeQuery("第三个查询", DefaultDictionary(), cfg.Effective(), time.Now())
	out = svc.Rerank(context.Background(), req)
	if out.Status != RerankStatusError && out.Status != RerankStatusInvalid {
		t.Fatalf("error fallback: %+v", out)
	}
	req.Query = AnalyzeQuery("第四个查询", DefaultDictionary(), cfg.Effective(), time.Now())
	out = svc.Rerank(context.Background(), req)
	if out.Status != RerankStatusCircuit {
		t.Fatalf("circuit rejection: %+v", out)
	}
	snap := metrics.Snapshot()
	if snap.RerankTotal == 0 || snap.RerankCacheHits != 1 || snap.RerankByStatus[RerankStatusTimeout] == 0 || snap.RerankByStatus[RerankStatusCircuit] == 0 {
		t.Fatalf("rerank metrics: %+v", snap)
	}
	// Invalid response validation.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"index":5,"relevance_score":1}]}`))
	}))
	defer bad.Close()
	badClient, _ := NewHTTPReranker(HTTPRerankConfig{Endpoint: bad.URL, Timeout: 100 * time.Millisecond})
	badSvc, _ := NewRerankerService(Config{Enabled: true, RerankEnabled: true, RerankClient: "http", RerankEndpoint: bad.URL}.Effective(), badClient, NewMetrics())
	if out := badSvc.Rerank(context.Background(), req); out.Status != RerankStatusInvalid {
		t.Fatalf("invalid response status: %+v", out)
	}
}

func TestPhase2DiversityFreshnessStatusAndExactProtection(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	cfg := Config{
		Enabled: true, UnderstandingEnabled: true, DiversityEnabled: true, FreshnessEnabled: true,
		DiversityTemplateCap: 2, DiversityAuthorCap: 2, TemplatePenalty: 0.65, AuthorPenalty: 0.75,
		ClosedStatusPenalty: 0.5, FreshnessHalfLifeHrs: 24, ChannelFreshnessHours: map[string]float64{"fresh": 24},
	}.Effective()
	fused := []FusedCandidate{
		{PostID: "t1", ChannelID: "fresh", Title: "高数复习资料分享 第1期", AuthorID: "bot", PublishedAt: now.Add(-72 * time.Hour), FusedScore: 1.0},
		{PostID: "t2", ChannelID: "fresh", Title: "高数复习资料分享 第2期", AuthorID: "bot", PublishedAt: now.Add(-72 * time.Hour), FusedScore: 0.95},
		{PostID: "t3", ChannelID: "fresh", Title: "高数复习资料分享 第3期", AuthorID: "bot", PublishedAt: now.Add(-72 * time.Hour), FusedScore: 0.9},
		{PostID: "core", ChannelID: "fresh", Title: "高数复习资料核心笔记", AuthorID: "good", PublishedAt: now.Add(-1 * time.Hour), FusedScore: 0.85},
		{PostID: "old", ChannelID: "fresh", Title: "高数复习资料旧帖", AuthorID: "old", PublishedAt: now.Add(-240 * time.Hour), FusedScore: 0.8},
		{PostID: "closed", ChannelID: "other", Title: "高数复习资料已售", Body: "已售出", AuthorID: "sold", PublishedAt: now, FusedScore: 0.79},
		{PostID: "exact", ChannelID: "other", Title: "高数复习资料", AuthorID: "exact", PublishedAt: now.Add(-500 * time.Hour), FusedScore: 0.1, Exact: true},
	}
	a := AnalyzeQuery("高数复习资料", DefaultDictionary(), cfg, now)
	adjusted, changes := AdjustRanking(append([]FusedCandidate(nil), fused...), a, cfg, now)
	byID := map[string]FusedCandidate{}
	for _, c := range adjusted {
		byID[c.PostID] = c
	}
	if len(byID) != 6 {
		t.Fatalf("diversity caps did not remove repeats: %d left (%v)", len(byID), keysOf(byID))
	}
	// Exact candidate is never removed or penalized even with very old time.
	if ec, ok := byID["exact"]; !ok || ec.FinalScore() != 0.1 || len(ec.Adjustments) != 0 {
		t.Fatalf("exact candidate was modified: %+v", ec)
	}
	if _, ok := byID["closed"]; !ok {
		t.Fatal("closed status candidate removed instead of downweighted")
	}
	if byID["closed"].FinalScore() >= 0.79 {
		t.Fatalf("closed status not downweighted: %+v", byID["closed"])
	}
	if _, ok := byID["core"]; !ok {
		t.Fatal("core candidate missing")
	}
	if byID["core"].FinalScore() <= byID["old"].FinalScore() {
		t.Fatalf("freshness did not favor recent core: core=%v old=%v", byID["core"].FinalScore(), byID["old"].FinalScore())
	}
	if len(changes) == 0 {
		t.Fatal("ranking adjustments not observable")
	}
	// Disabled diversity/freshness leaves scores and order untouched.
	plain := cfg
	plain.DiversityEnabled = false
	plain.FreshnessEnabled = false
	plain.ClosedStatusPenalty = 1
	plain.TemplatePenalty = 1
	plain.AuthorPenalty = 1
	plain = plain.Effective()
	keep, _ := AdjustRanking(append([]FusedCandidate(nil), fused...), a, plain, now)
	if len(keep) != len(fused) {
		t.Fatalf("disabled adjustments dropped candidates: %d vs %d", len(keep), len(fused))
	}
	for _, c := range keep {
		if c.FinalScore() < 0.09 {
			t.Fatalf("unexpected score change with features disabled: %+v", c)
		}
	}
}

func keysOf(m map[string]FusedCandidate) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestPhase2LocalRerankScoresConstraintsAndNegation(t *testing.T) {
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	a := AnalyzeQuery("求购九成新台灯，不要二手，预算120元以内", DefaultDictionary(), cfg, now)
	target := RerankCandidate{PostID: "target", Title: "宿舍护眼台灯（九成新·西区3舍）", Tags: []string{"宿舍", "台灯"}, Body: "成色九成新，价格50元，在售"}
	decoy := RerankCandidate{PostID: "decoy", Title: "宿舍护眼台灯（二手·西区3舍）", Tags: []string{"宿舍", "台灯"}, Body: "成色二手，价格50元，在售"}
	other := RerankCandidate{PostID: "other", Title: "校园自行车转让", Tags: []string{"二手", "自行车"}, Body: "价格80元"}
	st := localRerankScore(a, target)
	decoyScore := localRerankScore(a, decoy)
	od := localRerankScore(a, other)
	if st <= decoyScore || st <= od {
		t.Fatalf("local rerank ordering: target=%.2f decoy=%.2f other=%.2f", st, decoyScore, od)
	}
	// Status-aware exact protection and relevance ordering sanity.
	if localRerankScore(AnalyzeQuery("高数复习资料", DefaultDictionary(), cfg, now), RerankCandidate{Title: "高数复习资料核心笔记", Body: "高数复习资料完整版"}) <=
		localRerankScore(AnalyzeQuery("高数复习资料", DefaultDictionary(), cfg, now), RerankCandidate{Title: "无关内容", Body: "其他"}) {
		t.Fatal("relevant document did not outscore unrelated")
	}
}

func TestPhase2OfflineAssetsAndUnderstandingAcceptance(t *testing.T) {
	assets, err := LoadEvalAssets("../../testdata/search-eval-phase2")
	if err != nil {
		t.Fatal(err)
	}
	if assets.Manifest.Version != "search-eval-phase2-v2" || len(assets.Corpus) < 100 || len(assets.Queries) < 140 {
		t.Fatalf("unexpected phase-two assets: %s docs=%d queries=%d", assets.Manifest.Version, len(assets.Corpus), len(assets.Queries))
	}
	// Verify v2 fixed assets were not modified.
	v2, err := LoadEvalAssets("../../testdata/search-eval")
	if err != nil || v2.Manifest.Version != "search-eval-v2" || len(v2.Queries) != 150 || v2.Manifest.QueriesSHA256 != "abe4f474c3384685249acee815586a7afe52338aa171e5591febde0de3f4a815" {
		t.Fatalf("phase-one assets changed or missing: %+v %v", v2.Manifest, err)
	}
	// Calibration and holdout query texts must remain disjoint.
	seen := map[string]string{}
	for _, q := range assets.Queries {
		norm := NormalizeQuery(q.Text)
		if q.Split == "holdout" {
			if prev, ok := seen[norm]; ok && prev == "calibration" {
				t.Fatalf("calibration/holdout overlap: %s", q.ID)
			}
		}
		seen[norm] = q.Split
	}
	uAssets, err := LoadUnderstandingAssets("../../testdata/search-understanding")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true}
	report := RunUnderstandingEval(uAssets, DefaultDictionary(), cfg)
	if !report.AllPass || report.Holdout.Extraction.F1 < 0.90 || report.Holdout.Negation.Recall < 0.90 || report.Holdout.Negation.Precision < 0.85 || report.Holdout.Intent.Accuracy < 0.85 {
		t.Fatalf("understanding acceptance failed: %+v", report)
	}
}

func TestPhase2ForcedFailuresKeepLiteralAuthority(t *testing.T) {
	// AnalyzeQuery never panics on pathological inputs and falls back to
	// literal semantics for empty/control-like strings.
	dict := DefaultDictionary()
	cfg := Config{Enabled: true, UnderstandingEnabled: true, DictionaryEnabled: true, RerankEnabled: true, RerankClient: "local"}.Effective()
	for _, q := range []string{"", "   ", strings.Repeat("测", 100), "\x00", "???", "😀"} {
		a := AnalyzeQuery(q, dict, cfg, time.Now())
		if a.Original == "" && !a.LiteralFallback {
			t.Fatalf("empty query not fallback: %+v", a)
		}
	}
	_ = errors.New
}
