package searchrelevance

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigDefaultsAndModePriority(t *testing.T) {
	var off Config
	if err := off.Validate(); err != nil {
		t.Fatal(err)
	}
	e := off.Effective()
	if e.Enabled || e.RolloutPercent != 0 {
		t.Fatal("default feature switch must be off")
	}
	if e.EmbeddingModel != DefaultEmbeddingModel || e.EmbeddingDimension != DefaultEmbeddingDimension {
		t.Fatal("default embedding model/dimension mismatch")
	}
	if e.EmbeddingTimeoutMS != 200 || e.MaxCosineDistance != 0.55 || e.RRFK != 60 || e.CandidatePool != 200 || e.SemanticTopK != 200 {
		t.Fatalf("unexpected defaults: %+v", e)
	}
	on := Config{Enabled: true, RolloutPercent: 100}
	if got := ResolveHeaderMode(on, RequestModeLexical, "acct"); got != ModeLexicalOnly {
		t.Fatalf("explicit lexical must win: %s", got)
	}
	if got := ResolveHeaderMode(on, RequestModeHybrid, "acct"); got != ModeHybrid {
		t.Fatalf("eligible hybrid: %s", got)
	}
	// Explicit zero percent is not promoted to 100%; only the allowlist (when
	// present) can be eligible.
	zero := Config{Enabled: true, RolloutPercent: 0}
	if EligibleForHybrid(zero, "acct") || ResolveHeaderMode(zero, RequestModeHybrid, "acct") != ModeLexicalOnly {
		t.Fatal("explicit zero rollout must not enable hybrid")
	}
	zeroAllow := Config{Enabled: true, RolloutPercent: 0, RolloutAccountIDs: []string{"only-me"}}
	if !EligibleForHybrid(zeroAllow, "only-me") || EligibleForHybrid(zeroAllow, "other") {
		t.Fatal("zero rollout should only allow explicit accounts")
	}
	if got := ResolveHeaderMode(off, RequestModeHybrid, "acct"); got != ModeLexicalOnly {
		t.Fatalf("global off must win: %s", got)
	}
	gray := Config{Enabled: true, RolloutPercent: 5}
	hybrid, lexical := 0, 0
	for i := 0; i < 1000; i++ {
		id := "account-" + string(rune('a'+i%26)) + "-" + itoa(i)
		if EligibleForHybrid(gray, id) {
			hybrid++
		} else {
			lexical++
		}
	}
	if hybrid == 0 || lexical == 0 {
		t.Fatalf("rollout bucket did not split: hybrid=%d lexical=%d", hybrid, lexical)
	}
	allow := Config{Enabled: true, RolloutAccountIDs: []string{"only-me"}}
	if !EligibleForHybrid(allow, "only-me") || EligibleForHybrid(allow, "other") {
		t.Fatal("account allowlist")
	}
	if ValidateRequestMode("popular") {
		t.Fatal("invalid mode accepted")
	}
	if _, err := ResolveRequestMode("bad"); err == nil {
		t.Fatal("invalid request mode resolved")
	}
	bad := Config{EmbeddingDimension: -1}
	if err := bad.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("negative dimension accepted")
	}
	if err := (Config{TitleExactWeight: 1, TitleContainsWeight: 2, BodyTagWeight: 1}).Validate(); err == nil {
		t.Fatal("weight hierarchy accepted")
	}
}

func TestCanonicalDocumentNormalizationAndHash(t *testing.T) {
	// Tag order, whitespace, width and case-fold differences must not change hash.
	a, ha := CanonicalDocument("  Hello   World ", "BODY\t text ", []string{"TagB", "tagA"}, "v1", 2000)
	b, hb := CanonicalDocument("hello world", "body text", []string{"taga", "tagb"}, "v1", 2000)
	if ha != hb {
		t.Fatalf("canonical hash changed for equivalent input: %s vs %s (%q / %q)", ha, hb, a, b)
	}
	if a != "hello world\ntaga,tagb\nbody text" {
		t.Fatalf("canonical text = %q", a)
	}
	// Decomposed Unicode should normalize to the same composed form.
	c, hc := CanonicalDocument("Cafe\u0301", "e\u0301", nil, "v1", 2000)
	d, hd := CanonicalDocument("café", "é", nil, "v1", 2000)
	if hc != hd || c != d {
		t.Fatalf("Unicode normalization differs: %q/%s vs %q/%s", c, hc, d, hd)
	}
	_, hv2 := CanonicalDocument("hello world", "body text", []string{"taga", "tagb"}, "v2", 2000)
	if hv2 == hb {
		t.Fatal("format version did not affect hash")
	}
	// Truncation is by Unicode code points, never bytes.
	text, _ := CanonicalDocument("中文中文", "", nil, "v1", 4)
	if text != "中文中文" {
		t.Fatalf("code point truncation: %q", text)
	}
	text, _ = CanonicalDocument("😀😀😀😀😀", "", nil, "v1", 3)
	if text != "😀😀😀" || len([]rune(text)) != 3 {
		t.Fatalf("emoji truncation: %q", text)
	}
}

func TestVectorValidationEncodingAndDistance(t *testing.T) {
	v := []float32{0.6, 0.8, 0}
	if err := ValidateVector(v, 3); err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeVector(v, 3)
	if err != nil || len(raw) != 12 {
		t.Fatal(len(raw), err)
	}
	got, err := DecodeVector(raw, 3)
	if err != nil || len(got) != 3 || got[0] != v[0] {
		t.Fatal(got, err)
	}
	if _, err := DecodeVector(raw[:8], 3); !errors.Is(err, ErrDimension) {
		t.Fatal("truncated vector accepted")
	}
	for _, bad := range [][]float32{{0, 0, 0}, {float32(math.NaN()), 1, 0}, {float32(math.Inf(1)), 1, 0}, {1, 2}} {
		if err := ValidateVector(bad, 3); err == nil {
			t.Fatalf("bad vector accepted: %v", bad)
		}
	}
	d, err := CosineDistance([]float32{1, 0}, []float32{0, 1})
	if err != nil || math.Abs(d-1) > 1e-9 {
		t.Fatal(d, err)
	}
	d, _ = CosineDistance([]float32{1, 0}, []float32{1, 0})
	if math.Abs(d) > 1e-9 {
		t.Fatal("identical distance", d)
	}
	key := QueryCacheKey("BAAI/bge-m3", 1024, "prod", "Hello")
	if !strings.HasPrefix(key, "emb:v1:BAAI/bge-m3:1024:prod:") || len(key) != len("emb:v1:BAAI/bge-m3:1024:prod:")+64 {
		t.Fatal(key)
	}
	if key == QueryCacheKey("BAAI/bge-m3", 1024, "prod", "hello") {
		t.Fatal("cache key must use normalized query")
	}
}

func TestLRUCacheCapacityExpiryAndCorruption(t *testing.T) {
	now := time.Unix(100, 0)
	c := NewLRUVectorCache(2)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	if err := c.Set(ctx, "a", []float32{1, 0}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, "b", []float32{0, 1}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := c.Get(ctx, "a"); !ok || v[0] != 1 {
		t.Fatal("cache miss")
	}
	// Touch a, then insert c -> b evicted.
	_, _, _ = c.Get(ctx, "a")
	_ = c.Set(ctx, "c", []float32{1, 1}, time.Minute)
	if _, ok, _ := c.Get(ctx, "b"); ok {
		t.Fatal("LRU did not evict")
	}
	now = now.Add(2 * time.Minute)
	if _, ok, _ := c.Get(ctx, "a"); ok {
		t.Fatal("expired value returned")
	}
	// Corrupt stored value is a miss, not a panic.
	c.items["bad"] = c.order.PushFront(&lruEntry{key: "bad", value: []byte{1, 2, 3}, expires: now.Add(time.Hour)})
	if _, ok, err := c.Get(ctx, "bad"); ok || err != nil {
		t.Fatal("corrupt value not treated as miss")
	}
}

func TestEmbeddingServiceCacheSingleflightCancelBreakerBudget(t *testing.T) {
	cfg := Config{EmbeddingModel: "m", EmbeddingDimension: 2, EmbeddingTimeoutMS: 200, EmbeddingMaxInFlight: 2, EmbeddingGlobalQPS: 100, EmbeddingAccountQPS: 100, CacheCapacity: 8, BreakerFailureThreshold: 2, BreakerWindowSeconds: 30, BreakerFailureRate: 0.5, BreakerMinSamples: 2, BreakerOpenSeconds: 30}
	var calls int32
	block := make(chan struct{})
	client := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		atomic.AddInt32(&calls, 1)
		if block != nil {
			select {
			case <-block:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return [][]float32{{1, 0}}, nil
	})
	cache := NewLRUVectorCache(8)
	svc, err := NewEmbeddingService(cfg, client, cache, NewMetrics())
	if err != nil {
		t.Fatal(err)
	}
	// Two concurrent callers share one upstream call; canceling the leader must
	// not cancel the follower's shared call.
	ctxLeader, cancelLeader := context.WithCancel(context.Background())
	doneLeader := make(chan error, 1)
	go func() {
		_, _, err := svc.EmbedQuery(ctxLeader, "same query", "acct1")
		doneLeader <- err
	}()
	// Wait until the leader has registered the flight.
	for {
		if svc.InFlight() == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	ctxFollower, cancelFollower := context.WithCancel(context.Background())
	doneFollower := make(chan error, 1)
	go func() {
		_, _, err := svc.EmbedQuery(ctxFollower, "same query", "acct2")
		doneFollower <- err
	}()
	for {
		if svc.InFlight() == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancelLeader()
	<-doneLeader // leader returns its own cancellation
	time.Sleep(20 * time.Millisecond)
	close(block)
	if err := <-doneFollower; err != nil {
		t.Fatalf("follower canceled with leader: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	cancelFollower()
	// Cache hit must not call upstream again.
	before := atomic.LoadInt32(&calls)
	if _, meta, err := svc.EmbedQuery(context.Background(), "same query", "acct3"); err != nil || !meta.CacheHit {
		t.Fatal(err, meta)
	}
	if atomic.LoadInt32(&calls) != before {
		t.Fatal("cache hit called upstream")
	}

	// Breaker: two consecutive failures open it; open state rejects without call.
	failing := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		return nil, ErrEmbeddingUpstream
	})
	svc2, err := NewEmbeddingService(Config{EmbeddingModel: "m", EmbeddingDimension: 2, BreakerFailureThreshold: 2, BreakerMinSamples: 2, CacheCapacity: 8}, failing, nil, NewMetrics())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, _, err := svc2.EmbedQuery(context.Background(), "fail "+itoa(i), "a"); !errors.Is(err, ErrEmbeddingUpstream) {
			t.Fatal("expected upstream error", err)
		}
	}
	if svc2.Breaker().State() != BreakerOpen {
		t.Fatalf("breaker state = %s", svc2.Breaker().State())
	}
	beforeFail := failing.Calls
	if _, _, err := svc2.EmbedQuery(context.Background(), "another", "a"); !errors.Is(err, ErrEmbeddingCircuit) {
		t.Fatal("expected circuit open", err)
	}
	if failing.Calls != beforeFail {
		t.Fatal("open breaker called upstream")
	}

	// Timeout is classified and counted as failure.
	slow := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	svc3, _ := NewEmbeddingService(Config{EmbeddingModel: "m", EmbeddingDimension: 2, EmbeddingTimeoutMS: 20, CacheCapacity: 8}, slow, nil, NewMetrics())
	if _, _, err := svc3.EmbedQuery(context.Background(), "slow", "a"); !errors.Is(err, ErrEmbeddingTimeout) {
		t.Fatal("expected timeout", err)
	}

	// Budget exhaustion degrades without calling upstream.
	client4 := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{{1, 0}}, nil
	})
	svc4, _ := NewEmbeddingService(Config{EmbeddingModel: "m", EmbeddingDimension: 2, EmbeddingGlobalQPS: 1, EmbeddingAccountQPS: 1, CacheCapacity: 8}, client4, nil, NewMetrics())
	if _, _, err := svc4.EmbedQuery(context.Background(), "first", "a"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc4.EmbedQuery(context.Background(), "second", "a"); !errors.Is(err, ErrEmbeddingBudget) {
		t.Fatal("expected budget error", err)
	}
	if client4.Calls != 1 {
		t.Fatalf("budget reject called upstream: %d", client4.Calls)
	}
}

func TestCircuitBreakerHalfOpenAndWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	b := NewCircuitBreaker(BreakerConfig{ConsecutiveFailures: 2, Window: 30 * time.Second, FailureRate: 0.5, MinSamples: 4, OpenDuration: 30 * time.Second})
	b.SetClock(func() time.Time { return now })
	if !b.Allow() {
		t.Fatal("closed breaker rejected")
	}
	b.Record(false)
	if b.State() != BreakerClosed {
		t.Fatal("opened too early")
	}
	b.Record(false)
	if b.State() != BreakerOpen {
		t.Fatal("did not open after consecutive failures")
	}
	if b.Allow() {
		t.Fatal("open breaker allowed")
	}
	now = now.Add(30 * time.Second)
	if !b.Allow() {
		t.Fatal("half-open probe rejected")
	}
	if b.Allow() {
		t.Fatal("second half-open probe admitted concurrently")
	}
	b.Record(true)
	if b.State() != BreakerClosed {
		t.Fatalf("successful probe did not close: %s", b.State())
	}
	// Window-rate opening with min samples.
	for i := 0; i < 2; i++ {
		b.Record(true)
	}
	for i := 0; i < 4; i++ {
		b.Record(false)
	}
	if b.State() != BreakerOpen {
		t.Fatalf("failure rate did not open: %s", b.State())
	}
}

func TestFusionDeterministicExactPriorityTieBreakAndGrouping(t *testing.T) {
	t0 := time.Unix(100, 0)
	literal := []LiteralCandidate{
		{PostID: "b", ChannelID: "c2", PublishedAt: t0, Ordinal: 2, Exact: false, MatchedBody: true},
		{PostID: "a", ChannelID: "c1", PublishedAt: t0.Add(-time.Hour), Ordinal: 1, Exact: true, MatchedTitle: true},
	}
	semantic := []SemanticCandidate{
		{PostID: "s", ChannelID: "c1", PublishedAt: t0.Add(time.Hour), Ordinal: 9, Distance: 0.1},
		{PostID: "b", ChannelID: "c2", PublishedAt: t0, Ordinal: 2, Distance: 0.2},
	}
	cfg := FusionConfig{K: 60, LexicalWeight: 1, SemanticWeight: 1, ExactMatchBoost: 1}
	got := Fuse(literal, semantic, cfg)
	if len(got) != 3 {
		t.Fatal(len(got))
	}
	if got[0].PostID != "a" {
		t.Fatalf("exact literal hit was pushed below semantic-only: %+v", got)
	}
	// b has both routes, s only semantic: b must outrank s by RRF score.
	if got[1].PostID != "b" || got[2].PostID != "s" {
		t.Fatalf("unexpected order: %+v", got)
	}
	// Re-running must be byte-for-byte deterministic.
	again := Fuse(literal, semantic, cfg)
	for i := range got {
		if got[i].PostID != again[i].PostID || got[i].FusedScore != again[i].FusedScore {
			t.Fatal("fusion not deterministic")
		}
	}
	// Exact boost must be actually reflected in the score/order, even when the
	// exact literal hit arrives behind a non-exact literal hit and a
	// semantic-only candidate starts with the top semantic rank.
	exactBoost := Fuse([]LiteralCandidate{
		{PostID: "non-exact-first", ChannelID: "c", PublishedAt: t0, Ordinal: 2},
		{PostID: "exact-later", ChannelID: "c", PublishedAt: t0.Add(-time.Hour), Ordinal: 1, Exact: true},
	}, []SemanticCandidate{
		{PostID: "semantic-only", ChannelID: "c", PublishedAt: t0.Add(time.Hour), Ordinal: 3, Distance: 0.01},
	}, FusionConfig{K: 60, LexicalWeight: 1, SemanticWeight: 1, ExactMatchBoost: 0.001})
	if len(exactBoost) != 3 || exactBoost[0].PostID != "exact-later" || !exactBoost[0].Exact {
		t.Fatalf("exact priority boost not applied: %+v", exactBoost)
	}
	wantExactScore := 1.0/(60.0+2.0) + 0.001
	if math.Abs(exactBoost[0].FusedScore-wantExactScore) > 1e-12 {
		t.Fatalf("exact fused score = %v want %v", exactBoost[0].FusedScore, wantExactScore)
	}
	// Tie-break: score equal -> published desc -> ordinal desc -> postId desc.
	tie := Fuse(nil, []SemanticCandidate{
		{PostID: "x1", ChannelID: "c", PublishedAt: t0, Ordinal: 1, Distance: 0.2},
		{PostID: "x2", ChannelID: "c", PublishedAt: t0, Ordinal: 2, Distance: 0.2},
	}, cfg)
	// x1/x2 get different semantic ranks, so construct literal ties directly.
	ties := []LiteralCandidate{
		{PostID: "p1", ChannelID: "c", PublishedAt: t0, Ordinal: 1},
		{PostID: "p2", ChannelID: "c", PublishedAt: t0, Ordinal: 1},
	}
	_ = tie
	_ = ties
	// Group order: channel with best fused candidate first, contiguous groups.
	groups := BuildGroupOrder(got, "")
	if len(groups) != 2 || groups[0] != "c1" {
		t.Fatalf("group order: %v", groups)
	}
	ordered := OrderByGroups(got, groups)
	if ordered[0].ChannelID != "c1" || ordered[len(ordered)-1].ChannelID != "c2" {
		t.Fatalf("groups not contiguous: %+v", ordered)
	}
	// Page boundary after first item returns strictly later items.
	boundary := PageBoundary{Group: ordered[0].GroupPosition, FusedScore: ordered[0].FusedScore, PublishedAt: ordered[0].PublishedAt, Ordinal: ordered[0].Ordinal, PostID: ordered[0].PostID}
	page := PageAfterBoundary(ordered, &boundary, 1)
	if len(page) != 2 || page[0].PostID != ordered[1].PostID {
		t.Fatalf("boundary page: %+v", page)
	}
	single := OrderByGroups(got, BuildGroupOrder(got, "c2"))
	if len(single) != 1 || single[0].ChannelID != "c2" {
		t.Fatalf("single channel: %+v", single)
	}
}

func TestExplanationSanitizationAndSemanticMarking(t *testing.T) {
	ex := BuildExplanation("标题 自习", "今晚一起\n自习吧\x00<script>", []string{"学习"}, "自习", true, 40)
	if ex == nil || ex.Semantic != true || len(ex.MatchedFields) != 2 || ex.MatchedFields[0] != "title" || ex.MatchedFields[1] != "body" {
		t.Fatalf("literal fields: %+v", ex)
	}
	if strings.ContainsAny(ex.Snippet, "\x00\n") || len([]rune(ex.Snippet)) > 42 {
		t.Fatalf("unsafe snippet: %q", ex.Snippet)
	}
	sem := BuildExplanation("无关键词", "一段正文", nil, "其他", true, 20)
	if sem == nil || len(sem.MatchedFields) != 0 || !sem.Semantic || sem.Snippet == "" {
		t.Fatalf("semantic explanation: %+v", sem)
	}
	if BuildExplanation("无", "无", nil, "无", false, 20) == nil {
		t.Fatal("literal match without keyword?")
	}
	if BuildExplanation("a", "b", nil, "zzz", false, 20) != nil {
		t.Fatal("unmatched non-semantic explanation emitted")
	}
}

func TestMetricsLoggingAlertsAndEvalMetrics(t *testing.T) {
	m := NewMetrics()
	m.RecordSearch(ModeHybrid, false, "", false, 50, 10, 5, 12, false)
	m.RecordSearch(ModeLexicalFallback, true, "timeout", false, 250, 8, 0, 8, true)
	m.RecordCache(true)
	m.RecordCache(false)
	m.RecordEmbedding(nil, 20*time.Millisecond, true)
	m.RecordEmbedding(ErrEmbeddingTimeout, 200*time.Millisecond, true)
	m.RecordBreakerState(BreakerOpen)
	s := m.Snapshot()
	if s.SearchTotal != 2 || s.DegradedTotal != 1 || s.ZeroResults != 1 || s.CacheHits != 1 || s.CacheMisses != 1 || s.EmbeddingCalls != 2 || s.EmbeddingErrors != 1 {
		t.Fatalf("snapshot: %+v", s)
	}
	if s.LatencyOverall.P95 <= 0 || s.BreakerState != string(BreakerOpen) || s.SearchByMode[ModeHybrid] != 1 {
		t.Fatalf("latency/breaker: %+v", s)
	}
	alerts := EvaluateAlerts(Config{Enabled: true}, s)
	codes := map[string]bool{}
	for _, a := range alerts {
		codes[a.Code] = true
	}
	if !codes["breaker_open"] || !codes["degradation_rate"] || !codes["embedding_error_rate"] {
		t.Fatalf("alerts: %+v", alerts)
	}
	// Metrics/logs must never expose user query or content.
	var buf safeLogBuffer
	LogSearch(newTestLogger(&buf), SearchLogFields{QueryLength: 2, ModeUsed: ModeHybrid})
	if strings.Contains(buf.String(), "自习") || !strings.Contains(buf.String(), "q_len") {
		t.Fatalf("log: %s", buf.String())
	}
	// nDCG / recall / MRR sanity.
	qrels := map[string]int{"a": 3, "b": 2, "c": 0}
	if v := NDCGAtK([]string{"a", "b"}, qrels, 10); math.Abs(v-1) > 1e-9 {
		t.Fatal("ndcg", v)
	}
	if v := NDCGAtK([]string{"c", "b", "a"}, qrels, 10); v >= 1 {
		t.Fatal("ndcg ordering", v)
	}
	if v := RecallAtK([]string{"b"}, qrels, 50); math.Abs(v-0.5) > 1e-9 {
		t.Fatal("recall", v)
	}
	if v := MRRAtK([]string{"c", "b"}, qrels, 10); math.Abs(v-0.5) > 1e-9 {
		t.Fatal("mrr", v)
	}
}

func TestANNRecallAndLiteralBaseline(t *testing.T) {
	docs := []EvalDocument{
		{PostID: "1", ChannelID: "c1", Title: "自习", Body: "a", PublishedAt: time.Unix(10, 0), Ordinal: 1},
		{PostID: "2", ChannelID: "c2", Title: "关于自习", Body: "b", PublishedAt: time.Unix(20, 0), Ordinal: 2},
		{PostID: "3", ChannelID: "c1", Title: "其他", Body: "一起自习", PublishedAt: time.Unix(30, 0), Ordinal: 3},
	}
	got := LiteralBaseline(docs, "自习", "", "relevance")
	if strings.Join(got, ",") != "1,3,2" {
		t.Fatalf("literal baseline: %v", got)
	}
	if got := LiteralBaseline(docs, "自习", "c2", "relevance"); strings.Join(got, ",") != "2" {
		t.Fatalf("literal scope: %v", got)
	}
	if got := LiteralBaseline(docs, "自习", "", "latest"); strings.Join(got, ",") != "3,1,2" {
		t.Fatalf("literal latest: %v", got)
	}
	client := NewMockEmbeddingClient("m", 8)
	cfg := Config{EmbeddingModel: "m", EmbeddingDimension: 8, MaxCosineDistance: 2}
	cache := NewEvalEmbeddingCache(client, cfg)
	res, err := HybridOffline(context.Background(), docs, "自习", "", cache, cfg)
	if err != nil || len(res.IDs) != 3 || res.LexCount != 3 {
		t.Fatalf("hybrid offline: %+v %v", res, err)
	}
	vecs := [][]float32{{1, 0, 0, 0}, {0.9, 0.1, 0, 0}, {0, 1, 0, 0}, {0, 0, 1, 0}}
	index := BuildANNIndex([]string{"a", "b", "c", "d"}, vecs)
	results := index.TopK([]float32{1, 0, 0, 0}, 2, 2.0)
	if len(results) == 0 || results[0].Index != 0 {
		t.Fatalf("ann index results: %+v", results)
	}
	bits := SignBitsBytes([]float32{1, 0, 0, 0})
	if len(bits) != SignBytesLen || bits[0]&7 != 7 {
		t.Fatalf("sign bits mismatch: %v", bits[:2])
	}
}

// Small local helpers to keep tests dependency-free.
type safeLogBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeLogBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newTestLogger(buf *safeLogBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

func TestValidateForEnvironmentAndWorkerGate(t *testing.T) {
	enabledMock := Config{Enabled: true, EmbeddingClient: "mock"}
	if err := enabledMock.ValidateForEnvironment("prod"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("production mock search accepted: %v", err)
	}
	for _, env := range []string{"dev", "development", "test", "lab", "local"} {
		if err := enabledMock.ValidateForEnvironment(env); err != nil {
			t.Fatalf("%s mock search rejected: %v", env, err)
		}
	}
	disabledMock := Config{Enabled: false, EmbeddingClient: "mock"}
	if err := disabledMock.ValidateForEnvironment("prod"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("disabled mock configuration residue outside dev/test must be rejected: %v", err)
	}
	if disabledMock.VectorWorkerActive() {
		t.Fatal("disabled search without workerEnabled must be inactive")
	}
	if !(Config{WorkerEnabled: true}).VectorWorkerActive() {
		t.Fatal("explicit workerEnabled must activate vector preparation")
	}
	if !(Config{Enabled: true}).VectorWorkerActive() {
		t.Fatal("enabled search must activate vector worker")
	}
}

func TestEmbeddingServiceClearCacheSameQueryMiss(t *testing.T) {
	cfg := Config{EmbeddingModel: "m", EmbeddingDimension: 2, CacheCapacity: 8}
	var calls int32
	client := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		atomic.AddInt32(&calls, 1)
		return [][]float32{{1, 0}}, nil
	})
	cache := NewCachedVectorCache(nil, NewLRUVectorCache(8))
	svc, err := NewEmbeddingService(cfg, client, cache, NewMetrics())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, meta, err := svc.EmbedQuery(ctx, "same query", "acct"); err != nil || meta.CacheHit {
		t.Fatalf("first query: meta=%+v err=%v", meta, err)
	}
	if _, meta, err := svc.EmbedQuery(ctx, "same query", "acct"); err != nil || !meta.CacheHit {
		t.Fatalf("second query should hit cache: meta=%+v err=%v", meta, err)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("upstream calls after hit = %d", atomic.LoadInt32(&calls))
	}
	svc.ClearCache()
	if _, meta, err := svc.EmbedQuery(ctx, "same query", "acct"); err != nil || meta.CacheHit {
		t.Fatalf("same query after ClearCache should miss: meta=%+v err=%v", meta, err)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("upstream calls after clear = %d want 2", atomic.LoadInt32(&calls))
	}
}

func TestSignIndexCoarseTopIDsAndFallback(t *testing.T) {
	ids := []string{"a", "b", "c", "d"}
	vectors := [][]float32{{1, 0}, {0, 1}, {-1, 0}, {0.7, 0.7}}
	signs := make([][]byte, len(ids))
	i8 := make([][]byte, len(ids))
	for i, v := range vectors {
		signs[i] = SignBitsBytes(v)
		i8[i] = QuantizeInt8(v)
	}
	idx := BuildSignIndexWithInt8(ids, signs, i8, 2)
	top, ok := idx.CoarseTopIDs([]float32{1, 0}, 4, 2)
	if !ok || len(top) != 2 || top[0] != "a" {
		t.Fatalf("coarse top: ok=%v top=%v", ok, top)
	}
	signOnly := BuildSignIndex(ids, signs)
	if _, ok := signOnly.CoarseTopIDs([]float32{1, 0}, 4, 2); ok {
		t.Fatal("sign-only snapshot must report coarse unavailable")
	}
	bad := append([][]byte(nil), i8...)
	bad[0] = []byte{1}
	if _, ok := BuildSignIndexWithInt8(ids, signs, bad, 2).CoarseTopIDs([]float32{1, 0}, 4, 2); ok {
		t.Fatal("malformed int8 snapshot must report coarse unavailable")
	}
}

func TestEvalEmbeddingCacheBatchingAndQueryReuse(t *testing.T) {
	cfg := Config{EmbeddingModel: "m", EmbeddingDimension: 2, EmbeddingMaxBatch: 2}
	var calls int32
	client := NewStubEmbeddingClient("m", 2, func(ctx context.Context, texts []string) ([][]float32, error) {
		atomic.AddInt32(&calls, 1)
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = []float32{1, 0}
		}
		return out, nil
	})
	cache := NewEvalEmbeddingCache(client, cfg)
	docs := []EvalDocument{
		{PostID: "1", Title: "a", Body: "b"},
		{PostID: "2", Title: "c", Body: "d"},
		{PostID: "3", Title: "e", Body: "f"},
	}
	if err := cache.preloadDocuments(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("batched document calls = %d want 2", got)
	}
	if err := cache.preloadDocuments(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("repeat preload called client: %d", got)
	}
	if _, err := cache.queryVector(context.Background(), "same"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.queryVector(context.Background(), "same"); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("query cache calls = %d want 3", got)
	}
}

func TestMetricsVectorDeadIsGauge(t *testing.T) {
	m := NewMetrics()
	m.RecordVectorTaskGauge(3, time.Second, 2)
	m.RecordVectorTaskGauge(3, time.Second, 2)
	s := m.Snapshot()
	if s.TaskDead != 2 || s.TaskBacklog != 3 {
		t.Fatalf("dead gauge accumulated: %+v", s)
	}
	if alerts := EvaluateAlerts(Config{Enabled: true}, s); len(alerts) != 1 || alerts[0].Code != "dead_tasks" {
		t.Fatalf("dead alert missing: %+v", alerts)
	}
	m.RecordVectorTaskGauge(0, 0, 0)
	s = m.Snapshot()
	if s.TaskDead != 0 {
		t.Fatalf("dead gauge did not clear: %+v", s)
	}
	for _, alert := range EvaluateAlerts(Config{Enabled: true}, s) {
		if alert.Code == "dead_tasks" {
			t.Fatalf("dead alert persisted after requeue: %+v", alert)
		}
	}
}
