package searchrelevance

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"
)

// PerfOptions configures the fixed-seed synthetic performance harness.
type PerfOptions struct {
	Docs    int
	Rounds  int
	Queries int
	Dim     int
	Seed    int64
}

type PerfLatency struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
}

type PerfCaseResult struct {
	Category         string      `json:"category"`
	Keyword          string      `json:"keyword"`
	Literal          PerfLatency `json:"literal"`
	HybridCacheHit   PerfLatency `json:"hybridCacheHit"`
	HybridCacheMiss  PerfLatency `json:"hybridCacheMiss"`
	SamplesLiteral   []float64   `json:"samplesLiteralMs"`
	SamplesCacheHit  []float64   `json:"samplesCacheHitMs"`
	SamplesCacheMiss []float64   `json:"samplesCacheMissMs"`
}

type PerfReport struct {
	Docs           int              `json:"docs"`
	Rounds         int              `json:"rounds"`
	Queries        int              `json:"queries"`
	Dimension      int              `json:"dimension"`
	Seed           int64            `json:"seed"`
	Concurrency    int              `json:"concurrency"`
	Environment    string           `json:"environment"`
	Completed      bool             `json:"completed"`
	Cases          []PerfCaseResult `json:"cases"`
	TotalLiteral   PerfLatency      `json:"totalLiteral"`
	TotalCacheHit  PerfLatency      `json:"totalCacheHit"`
	TotalCacheMiss PerfLatency      `json:"totalCacheMiss"`
	ANNRecallAt50  float64          `json:"annRecallAt50"`
	ANNDocs        int              `json:"annDocs"`
	ANNRecallScope string           `json:"annRecallScope"`
}

var perfTopics = []string{"二手自行车", "图书馆自习", "高数复习", "宿舍台灯", "校园卡招领", "羽毛球拼单", "考研英语", "周末拼车", "电风扇", "计算机二级", "篮球组队", "旧教材回收", "校园网报修", "食堂窗口", "摄影社团", "兼职家教", "自行车锁", "收纳箱", "期末占座", "足球观赛"}

// GenerateSyntheticCorpus deterministically creates a fixed-distribution
// synthetic corpus with no personal data.
func GenerateSyntheticCorpus(n int, seed int64) []EvalDocument {
	if n <= 0 {
		n = 100000
	}
	rng := rand.New(rand.NewSource(seed))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]EvalDocument, n)
	for i := 0; i < n; i++ {
		topic := perfTopics[i%len(perfTopics)]
		channel := fmt.Sprintf("30000000-0000-4000-8000-%012d", i%10+1)
		docs[i] = EvalDocument{
			PostID:      fmt.Sprintf("40000000-0000-4000-8000-%012d", i+1),
			ChannelID:   channel,
			Title:       fmt.Sprintf("%s %s %04d", topic, perfTopics[(i*7)%len(perfTopics)], i%10000),
			Body:        fmt.Sprintf("%s 校内交易 编号 HN-2026-%06d 价格 %d 元 补充说明 自习 复习 图书馆", topic, i+1, 10+rng.Intn(500)),
			Tags:        []string{topic, "校园", fmt.Sprintf("标签%d", i%50)},
			PublishedAt: base.Add(time.Duration(i) * time.Minute),
			Ordinal:     int64(i + 1),
		}
	}
	return docs
}

func perfLatency(samples []float64) PerfLatency {
	return PerfLatency{Count: len(samples), P50: quantile(samples, 0.50), P95: quantile(samples, 0.95), P99: quantile(samples, 0.99)}
}

type perfPrepared struct {
	docs  []EvalDocument
	title []string
	body  []string
	tags  [][]string
	byID  map[string]int
}

func preparePerf(docs []EvalDocument) *perfPrepared {
	p := &perfPrepared{docs: docs, title: make([]string, len(docs)), body: make([]string, len(docs)), tags: make([][]string, len(docs)), byID: make(map[string]int, len(docs))}
	for i, d := range docs {
		p.byID[d.PostID] = i
		p.title[i] = strings.ToLower(d.Title)
		p.body[i] = strings.ToLower(d.Body)
		p.tags[i] = make([]string, len(d.Tags))
		for j, t := range d.Tags {
			p.tags[i][j] = strings.ToLower(t)
		}
	}
	return p
}

// literalBaselineFast mirrors LiteralBaseline with pre-folded fields, matching
// the online normalized-column literal path without per-query allocations.
func (p *perfPrepared) literalBaseline(keyword, channelID string) []string {
	type hit struct {
		idx       int
		relevance int
	}
	needle := strings.ToLower(strings.TrimSpace(keyword))
	if needle == "" {
		return nil
	}
	hits := make([]hit, 0, 256)
	for i, d := range p.docs {
		if channelID != "" && d.ChannelID != channelID {
			continue
		}
		rel := 0
		if strings.Contains(p.title[i], needle) {
			if p.title[i] == needle {
				rel = 3
			} else {
				rel = 2
			}
		}
		if rel == 0 && strings.Contains(p.body[i], needle) {
			rel = 1
		}
		if rel == 0 {
			for _, tag := range p.tags[i] {
				if strings.Contains(tag, needle) {
					rel = 1
					break
				}
			}
		}
		if rel > 0 {
			hits = append(hits, hit{i, rel})
		}
	}
	before := func(a, b hit) bool {
		if a.relevance != b.relevance {
			return a.relevance > b.relevance
		}
		da, db := p.docs[a.idx], p.docs[b.idx]
		if !da.PublishedAt.Equal(db.PublishedAt) {
			return da.PublishedAt.After(db.PublishedAt)
		}
		if da.Ordinal != db.Ordinal {
			return da.Ordinal > db.Ordinal
		}
		return da.PostID > db.PostID
	}
	if channelID != "" {
		sort.SliceStable(hits, func(i, j int) bool { return before(hits[i], hits[j]) })
		out := make([]string, len(hits))
		for i, h := range hits {
			out[i] = p.docs[h.idx].PostID
		}
		return out
	}
	leaders := make(map[string]hit)
	for _, h := range hits {
		ch := p.docs[h.idx].ChannelID
		old, ok := leaders[ch]
		if !ok || before(h, old) {
			leaders[ch] = h
		}
	}
	channels := make([]string, 0, len(leaders))
	for ch := range leaders {
		channels = append(channels, ch)
	}
	sort.SliceStable(channels, func(i, j int) bool {
		a, b := leaders[channels[i]], leaders[channels[j]]
		if before(a, b) {
			return true
		}
		if before(b, a) {
			return false
		}
		return channels[i] < channels[j]
	})
	pos := make(map[string]int, len(channels))
	for i, ch := range channels {
		pos[ch] = i
	}
	sort.SliceStable(hits, func(i, j int) bool {
		pi, pj := pos[p.docs[hits[i].idx].ChannelID], pos[p.docs[hits[j].idx].ChannelID]
		if pi != pj {
			return pi < pj
		}
		return before(hits[i], hits[j])
	})
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = p.docs[h.idx].PostID
	}
	return out
}

func hybridWithVectors(p *perfPrepared, vectors [][]float32, index *ANNIndex, qvec []float32, keyword string, cfg Config) []string {
	docs := p.docs
	e := cfg.Effective()
	literalIDs := p.literalBaseline(keyword, "")
	if len(literalIDs) > e.CandidatePool {
		literalIDs = literalIDs[:e.CandidatePool]
	}
	byID := p.byID
	needle := NormalizeQuery(keyword)
	var literal []LiteralCandidate
	for rank, id := range literalIDs {
		idx := byID[id]
		d := docs[idx]
		title, body := p.title[idx], p.body[idx]
		titleMatch, bodyMatch, tagMatch, exact := false, false, false, false
		if needle != "" {
			titleMatch = strings.Contains(title, needle)
			bodyMatch = strings.Contains(body, needle)
			for _, tag := range p.tags[idx] {
				if strings.Contains(tag, needle) {
					tagMatch = true
				}
				if tag == needle {
					exact = true
				}
			}
			if title == needle {
				exact = true
			}
			if bodyMatch && identifierKeyword(needle) {
				exact = true
			}
		}
		literal = append(literal, LiteralCandidate{
			PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt, Ordinal: d.Ordinal,
			Relevance: float64(3 - minInt(rank, 2)), Exact: exact, MatchedTitle: titleMatch,
			MatchedTags: tagMatch, MatchedBody: bodyMatch, Title: d.Title, Body: d.Body, Tags: d.Tags,
		})
	}
	type scored struct {
		idx  int
		dist float64
	}
	var all []scored
	if index != nil {
		for _, r := range index.TopK(qvec, e.SemanticTopK, e.MaxCosineDistance) {
			all = append(all, scored{r.Index, r.Distance})
		}
	} else {
		var qnorm float64
		for _, x := range qvec {
			qnorm += float64(x) * float64(x)
		}
		qnorm = math.Sqrt(qnorm)
		for i, v := range vectors {
			if len(v) != len(qvec) || qnorm == 0 {
				continue
			}
			var dot, n float64
			for j, x := range v {
				dot += float64(x) * float64(qvec[j])
				n += float64(x) * float64(x)
			}
			if n == 0 {
				continue
			}
			sim := dot / (math.Sqrt(n) * qnorm)
			if sim > 1 {
				sim = 1
			}
			if sim < -1 {
				sim = -1
			}
			dist := 1 - sim
			if dist <= e.MaxCosineDistance {
				all = append(all, scored{i, dist})
			}
		}
		sort.SliceStable(all, func(i, j int) bool {
			if all[i].dist != all[j].dist {
				return all[i].dist < all[j].dist
			}
			return docs[all[i].idx].PostID > docs[all[j].idx].PostID
		})
		if len(all) > e.SemanticTopK {
			all = all[:e.SemanticTopK]
		}
	}
	semantic := make([]SemanticCandidate, len(all))
	for i, s := range all {
		d := docs[s.idx]
		semantic[i] = SemanticCandidate{PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt, Ordinal: d.Ordinal, Distance: s.dist}
	}
	fused := Fuse(literal, semantic, FusionConfigFrom(e))
	groups := BuildGroupOrder(fused, "")
	ordered := OrderByGroups(fused, groups)
	out := make([]string, len(ordered))
	for i, c := range ordered {
		out[i] = c.PostID
	}
	return out
}

func containsFold(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexFold(haystack, needle) >= 0
}
func indexFold(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

// RunPerf executes the synthetic single-concurrency performance harness. It
// measures literal baseline and hybrid ranking with cached/uncached query
// embeddings using the local mock client; it never calls external services.
func RunPerf(ctx context.Context, opts PerfOptions) (PerfReport, error) {
	if opts.Docs <= 0 {
		opts.Docs = 100000
	}
	if opts.Rounds <= 0 {
		opts.Rounds = 3
	}
	if opts.Queries <= 0 {
		opts.Queries = 12
	}
	if opts.Dim <= 0 {
		opts.Dim = DefaultEmbeddingDimension
	}
	if opts.Seed == 0 {
		opts.Seed = 20261222
	}
	cfg := Config{EmbeddingModel: DefaultEmbeddingModel, EmbeddingDimension: opts.Dim, MaxCosineDistance: 0.55}
	client := NewMockEmbeddingClient(cfg.EmbeddingModel, opts.Dim)
	docs := GenerateSyntheticCorpus(opts.Docs, opts.Seed)
	prepared := preparePerf(docs)
	vectors := make([][]float32, len(docs))
	for i, d := range docs {
		text, _ := CanonicalDocument(d.Title, d.Body, d.Tags, cfg.FormatVersion, cfg.MaxDocumentCodePoints)
		v, err := client.Embed(ctx, []string{text})
		if err != nil {
			return PerfReport{}, err
		}
		vectors[i] = v[0]
	}
	type queryCase struct {
		category, keyword string
	}
	cases := []queryCase{
		{"exact", perfTopics[0] + " " + perfTopics[7] + " 0000"},
		{"identifier", "HN-2026-000001"},
		{"paraphrase", "图书馆 自习 复习"},
		{"colloquial", "出个自行车有人要吗"},
		{"typo_pinyin", "tushuguan zixi"},
		{"garbage", "zzzzxxxxyyyy"},
	}
	ids := make([]string, len(docs))
	for i := range docs {
		ids[i] = docs[i].PostID
	}
	index := BuildANNIndex(ids, vectors)
	report := PerfReport{Docs: opts.Docs, Rounds: opts.Rounds, Queries: len(cases), Dimension: opts.Dim, Seed: opts.Seed, Concurrency: 1, Environment: "synthetic-local-mock+ann-lsh", Completed: true}
	var allLiteral, allHit, allMiss []float64
	for _, qc := range cases {
		result := PerfCaseResult{Category: qc.category, Keyword: qc.keyword}
		// Warm cache once for cache-hit samples.
		warmSvc, err := NewEmbeddingService(cfg, client, NewLRUVectorCache(64), NewMetrics())
		if err != nil {
			return report, err
		}
		if _, _, err := warmSvc.EmbedQuery(ctx, qc.keyword, "perf"); err != nil {
			return report, err
		}
		for round := 0; round < opts.Rounds; round++ {
			// Literal baseline.
			start := time.Now()
			_ = prepared.literalBaseline(qc.keyword, "")
			lit := float64(time.Since(start).Microseconds()) / 1000
			result.SamplesLiteral = append(result.SamplesLiteral, lit)
			allLiteral = append(allLiteral, lit)
			// Hybrid with cache hit.
			start = time.Now()
			qvec, _, err := warmSvc.EmbedQuery(ctx, qc.keyword, "perf")
			if err != nil {
				return report, err
			}
			_ = hybridWithVectors(prepared, vectors, index, qvec, qc.keyword, cfg)
			hit := float64(time.Since(start).Microseconds()) / 1000
			result.SamplesCacheHit = append(result.SamplesCacheHit, hit)
			allHit = append(allHit, hit)
			// Hybrid with cache miss (fresh empty cache each sample).
			missSvc, err := NewEmbeddingService(cfg, client, NewLRUVectorCache(8), NewMetrics())
			if err != nil {
				return report, err
			}
			start = time.Now()
			qvec, _, err = missSvc.EmbedQuery(ctx, qc.keyword, "perf")
			if err != nil {
				return report, err
			}
			_ = hybridWithVectors(prepared, vectors, index, qvec, qc.keyword, cfg)
			miss := float64(time.Since(start).Microseconds()) / 1000
			result.SamplesCacheMiss = append(result.SamplesCacheMiss, miss)
			allMiss = append(allMiss, miss)
		}
		result.Literal = perfLatency(result.SamplesLiteral)
		result.HybridCacheHit = perfLatency(result.SamplesCacheHit)
		result.HybridCacheMiss = perfLatency(result.SamplesCacheMiss)
		report.Cases = append(report.Cases, result)
	}
	report.TotalLiteral = perfLatency(allLiteral)
	report.TotalCacheHit = perfLatency(allHit)
	report.TotalCacheMiss = perfLatency(allMiss)
	report.ANNDocs = len(docs)
	recallQueries := syntheticRecallQueries(docs, 12)
	report.ANNRecallScope = "fixed_100k_synthetic_recall_queries"
	if recall, err := annRecallForQueries(ctx, func(ctx context.Context, text string) ([]float32, error) {
		vs, err := client.Embed(ctx, []string{text})
		if err != nil {
			return nil, err
		}
		if len(vs) != 1 {
			return nil, ErrEmbeddingInvalid
		}
		return vs[0], nil
	}, index, vectors, recallQueries); err == nil {
		report.ANNRecallAt50 = recall
	}
	return report, nil
}
