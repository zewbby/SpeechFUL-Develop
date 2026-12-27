package searchrelevance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// EvalDocument is one fixed offline corpus document.
type EvalDocument struct {
	PostID      string    `json:"postId"`
	ChannelID   string    `json:"channelId"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	Tags        []string  `json:"tags,omitempty"`
	AuthorID    string    `json:"authorId,omitempty"`
	PublishedAt time.Time `json:"publishedAt"`
	Ordinal     int64     `json:"ordinal"`
}

// EvalQuery is one query in the fixed evaluation set. Categories are:
// exact, identifier, paraphrase, colloquial, typo_pinyin, garbage.
type EvalQuery struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Category string `json:"category"`
	Split    string `json:"split"` // calibration or holdout
}

// EvalJudgment is one 0-3 relevance label.
type EvalJudgment struct {
	QueryID string `json:"queryId"`
	PostID  string `json:"postId"`
	Grade   int    `json:"grade"`
}

type EvalManifest struct {
	Version       string `json:"version"`
	Description   string `json:"description"`
	Source        string `json:"source"`
	CorpusSHA256  string `json:"corpusSha256"`
	QueriesSHA256 string `json:"queriesSha256"`
	QrelsSHA256   string `json:"qrelsSha256"`
}

type EvalAssets struct {
	Manifest EvalManifest   `json:"manifest"`
	Corpus   []EvalDocument `json:"corpus"`
	Queries  []EvalQuery    `json:"queries"`
	Qrels    []EvalJudgment `json:"qrels"`
}

var EvalCategories = []string{"exact", "identifier", "paraphrase", "colloquial", "typo_pinyin", "garbage", "negation_attribute", "diversity"}

// LoadEvalAssets reads a fixed directory containing corpus.json, queries.json,
// qrels.json and manifest.json. It rejects duplicate ids and invalid grades.
func LoadEvalAssets(dir string) (EvalAssets, error) {
	var a EvalAssets
	rawManifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return a, err
	}
	if err = json.Unmarshal(rawManifest, &a.Manifest); err != nil {
		return a, err
	}
	read := func(name string, out any) ([]byte, error) {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		return raw, json.Unmarshal(raw, out)
	}
	verifyHash := func(name, expected string) error {
		if expected == "" {
			return fmt.Errorf("evaluation manifest missing %s hash", name)
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		// Manifest hashes are defined over canonical LF bytes; Windows
		// checkouts may introduce CRLF without changing the frozen asset.
		canonical := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		sum := sha256.Sum256(canonical)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), expected) {
			return fmt.Errorf("evaluation asset %s sha256 mismatch", name)
		}
		return nil
	}
	if err := verifyHash("corpus.json", a.Manifest.CorpusSHA256); err != nil {
		return a, err
	}
	if err := verifyHash("queries.json", a.Manifest.QueriesSHA256); err != nil {
		return a, err
	}
	if err := verifyHash("qrels.json", a.Manifest.QrelsSHA256); err != nil {
		return a, err
	}
	if _, err := read("corpus.json", &a.Corpus); err != nil {
		return a, err
	}
	if _, err := read("queries.json", &a.Queries); err != nil {
		return a, err
	}
	if _, err := read("qrels.json", &a.Qrels); err != nil {
		return a, err
	}
	if len(a.Corpus) == 0 || len(a.Queries) == 0 {
		return a, fmt.Errorf("empty evaluation assets")
	}
	docIDs := make(map[string]bool, len(a.Corpus))
	for _, d := range a.Corpus {
		if d.PostID == "" || docIDs[d.PostID] {
			return a, fmt.Errorf("duplicate or empty corpus post id")
		}
		docIDs[d.PostID] = true
	}
	seenQ := make(map[string]bool, len(a.Queries))
	normBySplit := map[string]map[string]string{"calibration": {}, "holdout": {}}
	for _, q := range a.Queries {
		if q.ID == "" || seenQ[q.ID] || q.Text == "" || !validEvalCategory(q.Category) || (q.Split != "calibration" && q.Split != "holdout") {
			return a, fmt.Errorf("invalid evaluation query %q", q.ID)
		}
		seenQ[q.ID] = true
		norm := normalizePhase2(q.Text)
		if prev, ok := normBySplit[q.Split][norm]; ok {
			return a, fmt.Errorf("duplicate normalized query text %s/%s", prev, q.ID)
		}
		normBySplit[q.Split][norm] = q.ID
	}
	for norm, id := range normBySplit["calibration"] {
		if other, ok := normBySplit["holdout"][norm]; ok {
			return a, fmt.Errorf("normalized calibration/holdout overlap %s/%s", id, other)
		}
	}
	for _, j := range a.Qrels {
		if !seenQ[j.QueryID] || !docIDs[j.PostID] || j.Grade < 0 || j.Grade > 3 {
			return a, fmt.Errorf("invalid qrel %s/%s", j.QueryID, j.PostID)
		}
	}
	return a, nil
}

func validEvalCategory(c string) bool {
	for _, x := range EvalCategories {
		if x == c {
			return true
		}
	}
	return false
}

// LiteralBaseline is the offline model of the current online literal search:
// case-insensitive literal substring over title/body/tags, exact title (3),
// title contains (2), body/tag (1), then publishedAt desc, ordinal desc,
// postId desc, with contiguous channel grouping fixed by each group's leader.
// It is deliberately not a tokenized "new lexical" implementation.
func LiteralBaseline(docs []EvalDocument, keyword, channelID, sortMode string) []string {
	type hit struct {
		doc       EvalDocument
		relevance int
	}
	needle := strings.ToLower(strings.TrimSpace(keyword))
	if needle == "" {
		return nil
	}
	var hits []hit
	for _, d := range docs {
		if channelID != "" && d.ChannelID != channelID {
			continue
		}
		title := strings.ToLower(d.Title)
		body := strings.ToLower(d.Body)
		rel := 0
		if strings.Contains(title, needle) {
			if title == needle {
				rel = 3
			} else {
				rel = 2
			}
		}
		if rel == 0 && strings.Contains(body, needle) {
			rel = 1
		}
		if rel == 0 {
			for _, tag := range d.Tags {
				if strings.Contains(strings.ToLower(tag), needle) {
					rel = 1
					break
				}
			}
		}
		if rel > 0 {
			hits = append(hits, hit{doc: d, relevance: rel})
		}
	}
	before := func(a, b hit) bool {
		if sortMode == "latest" {
			if !a.doc.PublishedAt.Equal(b.doc.PublishedAt) {
				return a.doc.PublishedAt.After(b.doc.PublishedAt)
			}
			if a.doc.Ordinal != b.doc.Ordinal {
				return a.doc.Ordinal > b.doc.Ordinal
			}
			return a.doc.PostID > b.doc.PostID
		}
		if a.relevance != b.relevance {
			return a.relevance > b.relevance
		}
		if !a.doc.PublishedAt.Equal(b.doc.PublishedAt) {
			return a.doc.PublishedAt.After(b.doc.PublishedAt)
		}
		if a.doc.Ordinal != b.doc.Ordinal {
			return a.doc.Ordinal > b.doc.Ordinal
		}
		return a.doc.PostID > b.doc.PostID
	}
	if channelID != "" {
		sort.SliceStable(hits, func(i, j int) bool { return before(hits[i], hits[j]) })
		out := make([]string, len(hits))
		for i, h := range hits {
			out[i] = h.doc.PostID
		}
		return out
	}
	leaders := make(map[string]hit)
	for _, h := range hits {
		old, ok := leaders[h.doc.ChannelID]
		if !ok || before(h, old) {
			leaders[h.doc.ChannelID] = h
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
		pi, pj := pos[hits[i].doc.ChannelID], pos[hits[j].doc.ChannelID]
		if pi != pj {
			return pi < pj
		}
		return before(hits[i], hits[j])
	})
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.doc.PostID
	}
	return out
}

// EvalEmbeddingCache computes document embeddings keyed by canonical content
// hash and query embeddings keyed by normalized query text. Only canonical
// visible document text and normalized queries are sent to the client.
type EvalEmbeddingCache struct {
	client  EmbeddingClient
	cfg     Config
	vectors map[string][]float32
	queries map[string][]float32
}

func NewEvalEmbeddingCache(client EmbeddingClient, cfg Config) *EvalEmbeddingCache {
	return &EvalEmbeddingCache{client: client, cfg: cfg.Effective(), vectors: make(map[string][]float32), queries: make(map[string][]float32)}
}

func (e *EvalEmbeddingCache) batchSize() int {
	n := e.cfg.EmbeddingMaxBatch
	if n <= 0 {
		n = 32
	}
	return n
}

func (e *EvalEmbeddingCache) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += e.batchSize() {
		end := start + e.batchSize()
		if end > len(texts) {
			end = len(texts)
		}
		vs, err := e.client.Embed(ctx, texts[start:end])
		if err != nil {
			return nil, fmt.Errorf("embed batch at %d: %w", start, err)
		}
		if len(vs) != end-start {
			return nil, ErrEmbeddingInvalid
		}
		for _, v := range vs {
			if err := ValidateVector(v, e.cfg.EmbeddingDimension); err != nil {
				return nil, err
			}
		}
		out = append(out, vs...)
	}
	return out, nil
}

// preloadDocuments embeds all missing canonical document texts in bounded
// batches. It is a latency optimization for HTTP clients and preserves the
// exact same cache keys used by documentVector.
func (e *EvalEmbeddingCache) preloadDocuments(ctx context.Context, docs []EvalDocument) error {
	texts := make([]string, 0, len(docs))
	hashes := make([]string, 0, len(docs))
	seen := make(map[string]bool, len(docs))
	for _, d := range docs {
		text, hash := CanonicalDocument(d.Title, d.Body, d.Tags, e.cfg.FormatVersion, e.cfg.MaxDocumentCodePoints)
		if _, ok := e.vectors[hash]; ok || seen[hash] {
			continue
		}
		seen[hash] = true
		hashes = append(hashes, hash)
		texts = append(texts, text)
	}
	if len(texts) == 0 {
		return nil
	}
	vs, err := e.embedBatch(ctx, texts)
	if err != nil {
		return fmt.Errorf("preload documents: %w", err)
	}
	for i, hash := range hashes {
		e.vectors[hash] = vs[i]
	}
	return nil
}

// preloadQueries embeds normalized queries in bounded batches.
func (e *EvalEmbeddingCache) preloadQueries(ctx context.Context, queries []EvalQuery) error {
	texts := make([]string, 0, len(queries))
	seen := make(map[string]bool, len(queries))
	for _, q := range queries {
		text := NormalizeQuery(q.Text)
		if _, ok := e.queries[text]; ok || seen[text] {
			continue
		}
		seen[text] = true
		texts = append(texts, text)
	}
	if len(texts) == 0 {
		return nil
	}
	vs, err := e.embedBatch(ctx, texts)
	if err != nil {
		return fmt.Errorf("preload queries: %w", err)
	}
	for i, text := range texts {
		e.queries[text] = vs[i]
	}
	return nil
}

func (e *EvalEmbeddingCache) documentVector(ctx context.Context, d EvalDocument) ([]float32, error) {
	text, hash := CanonicalDocument(d.Title, d.Body, d.Tags, e.cfg.FormatVersion, e.cfg.MaxDocumentCodePoints)
	if v, ok := e.vectors[hash]; ok {
		return v, nil
	}
	vs, err := e.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vs) != 1 {
		return nil, ErrEmbeddingInvalid
	}
	if err := ValidateVector(vs[0], e.cfg.EmbeddingDimension); err != nil {
		return nil, err
	}
	e.vectors[hash] = vs[0]
	return vs[0], nil
}

func (e *EvalEmbeddingCache) queryVector(ctx context.Context, text string) ([]float32, error) {
	if v, ok := e.queries[text]; ok {
		return v, nil
	}
	vs, err := e.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vs) != 1 {
		return nil, ErrEmbeddingInvalid
	}
	if err := ValidateVector(vs[0], e.cfg.EmbeddingDimension); err != nil {
		return nil, err
	}
	e.queries[text] = vs[0]
	return vs[0], nil
}

// HybridOfflineResult is the ordered result of the offline hybrid model.
type HybridOfflineResult struct {
	IDs        []string
	LexCount   int
	SemCount   int
	FusedCount int
}

// HybridOffline mirrors the production hybrid ranking over the fixed corpus:
// literal pool + thresholded semantic top-K, RRF fusion and channel grouping.
func HybridOffline(ctx context.Context, docs []EvalDocument, keyword, channelID string, cache *EvalEmbeddingCache, cfg Config) (HybridOfflineResult, error) {
	var res HybridOfflineResult
	e := cfg.Effective()
	literalIDs := LiteralBaseline(docs, keyword, channelID, "relevance")
	if len(literalIDs) > e.CandidatePool {
		literalIDs = literalIDs[:e.CandidatePool]
	}
	byID := make(map[string]EvalDocument, len(docs))
	for _, d := range docs {
		byID[d.PostID] = d
	}
	needle := NormalizeQuery(keyword)
	var literal []LiteralCandidate
	for rank, id := range literalIDs {
		d := byID[id]
		title, body := NormalizeQuery(d.Title), NormalizeQuery(d.Body)
		tagMatch := false
		for _, tag := range d.Tags {
			if strings.Contains(NormalizeQuery(tag), needle) {
				tagMatch = true
				break
			}
		}
		titleMatch := strings.Contains(title, needle)
		bodyMatch := strings.Contains(body, needle)
		exact := title == needle
		if !exact {
			for _, tag := range d.Tags {
				if NormalizeQuery(tag) == needle {
					exact = true
					break
				}
			}
		}
		if !exact && bodyMatch && identifierKeyword(needle) {
			exact = true
		}
		literal = append(literal, LiteralCandidate{
			PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt, Ordinal: d.Ordinal,
			Relevance: float64(3 - minInt(rank, 2)), Exact: exact, MatchedTitle: titleMatch,
			MatchedTags: tagMatch, MatchedBody: bodyMatch, Title: d.Title, Body: d.Body, Tags: d.Tags,
		})
	}
	res.LexCount = len(literal)
	qvec, err := cache.queryVector(ctx, NormalizeQuery(keyword))
	if err != nil {
		return res, err
	}
	var semantic []SemanticCandidate
	for _, d := range docs {
		if channelID != "" && d.ChannelID != channelID {
			continue
		}
		dv, err := cache.documentVector(ctx, d)
		if err != nil {
			return res, err
		}
		dist, err := CosineDistance(qvec, dv)
		if err != nil {
			return res, err
		}
		if dist <= e.MaxCosineDistance {
			semantic = append(semantic, SemanticCandidate{PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt, Ordinal: d.Ordinal, Distance: dist, Title: d.Title, Body: d.Body, Tags: d.Tags})
		}
	}
	sort.SliceStable(semantic, func(i, j int) bool {
		a, b := semantic[i], semantic[j]
		if a.Distance != b.Distance {
			return a.Distance < b.Distance
		}
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal > b.Ordinal
		}
		return a.PostID > b.PostID
	})
	if len(semantic) > e.SemanticTopK {
		semantic = semantic[:e.SemanticTopK]
	}
	res.SemCount = len(semantic)
	fused := Fuse(literal, semantic, FusionConfigFrom(e))
	res.FusedCount = len(fused)
	groups := BuildGroupOrder(fused, channelID)
	ordered := OrderByGroups(fused, groups)
	res.IDs = make([]string, len(ordered))
	for i, c := range ordered {
		res.IDs[i] = c.PostID
	}
	return res, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// DCG computes discounted cumulative gain with the standard 2^grade-1 rule.
func DCG(grades []int, k int) float64 {
	if k > len(grades) {
		k = len(grades)
	}
	var sum float64
	for i := 0; i < k; i++ {
		if grades[i] > 0 {
			sum += (math.Pow(2, float64(grades[i])) - 1) / math.Log2(float64(i+2))
		}
	}
	return sum
}

func NDCGAtK(ranked []string, qrels map[string]int, k int) float64 {
	grades := make([]int, 0, len(ranked))
	for _, id := range ranked {
		if len(grades) == k {
			break
		}
		grades = append(grades, qrels[id])
	}
	ideal := make([]int, 0, len(qrels))
	for _, g := range qrels {
		if g > 0 {
			ideal = append(ideal, g)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ideal)))
	denom := DCG(ideal, k)
	if denom == 0 {
		return 0
	}
	return DCG(grades, k) / denom
}

func RecallAtK(ranked []string, qrels map[string]int, k int) float64 {
	relevant := 0
	for _, g := range qrels {
		if g >= 2 {
			relevant++
		}
	}
	if relevant == 0 {
		return 0
	}
	found := 0
	seen := make(map[string]bool)
	for i, id := range ranked {
		if i >= k {
			break
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if qrels[id] >= 2 {
			found++
		}
	}
	return float64(found) / float64(relevant)
}

func MRRAtK(ranked []string, qrels map[string]int, k int) float64 {
	for i, id := range ranked {
		if i >= k {
			break
		}
		if qrels[id] >= 2 {
			return 1 / float64(i+1)
		}
	}
	return 0
}

type CategoryMetrics struct {
	Queries          int     `json:"queries"`
	NDCGAt10         float64 `json:"ndcgAt10"`
	NDCGAt20         float64 `json:"ndcgAt20"`
	RecallAt50       float64 `json:"recallAt50"`
	MRRAt10          float64 `json:"mrrAt10"`
	ZeroResultRate   float64 `json:"zeroResultRate"`
	ExactNonDegraded float64 `json:"exactNonDegraded,omitempty"`
	GarbageBadRate   float64 `json:"garbageBadRate,omitempty"`
	SemCountMean     float64 `json:"semCountMean,omitempty"`
}

type EvalRunReport struct {
	Version                  string                     `json:"version"`
	Split                    string                     `json:"split"`
	Params                   map[string]any             `json:"params"`
	Baseline                 map[string]CategoryMetrics `json:"baseline"`
	Hybrid                   map[string]CategoryMetrics `json:"hybrid"`
	BaselineOverall          CategoryMetrics            `json:"baselineOverall"`
	HybridOverall            CategoryMetrics            `json:"hybridOverall"`
	SemCountDistribution     map[string]int             `json:"semCountDistribution,omitempty"`
	EmbeddingClient          string                     `json:"embeddingClient,omitempty"`
	EmbeddingEndpoint        string                     `json:"embeddingEndpoint,omitempty"`
	ANNRecallAt50            float64                    `json:"annRecallAt50"`
	ANNRecallAt50Source      string                     `json:"annRecallAt50Source,omitempty"`
	ANNRecallAt50Large       float64                    `json:"annRecallAt50Large,omitempty"`
	ANNDocsLarge             int                        `json:"annDocsLarge,omitempty"`
	ANNRecallAt50LargeSource string                     `json:"annRecallAt50LargeSource,omitempty"`
	ANNRecallAt50LargeNote   string                     `json:"annRecallAt50LargeNote,omitempty"`
}

// RunEval evaluates baseline and hybrid models on one split (or all if split="")
// and includes small-corpus ANN recall. Existing callers keep this behavior.
func RunEval(ctx context.Context, assets EvalAssets, client EmbeddingClient, cfg Config, split string) (EvalRunReport, error) {
	cache := NewEvalEmbeddingCache(client, cfg)
	return RunEvalWithCache(ctx, assets, cache, cfg, split, true)
}

// RunEvalWithCache evaluates baseline and hybrid models using a caller-owned
// embedding cache. Reusing the cache across parameter sweeps avoids repeated
// HTTP embedding calls while keeping evaluation inputs identical. When
// includeANN is false the report leaves ANNRecallAt50 at zero so callers can
// compute it once separately.
func RunEvalWithCache(ctx context.Context, assets EvalAssets, cache *EvalEmbeddingCache, cfg Config, split string, includeANN bool) (EvalRunReport, error) {
	e := cfg.Effective()
	report := EvalRunReport{
		Version: assets.Manifest.Version, Split: split,
		Params: map[string]any{
			"rrfK": e.RRFK, "lexicalWeight": e.LexicalWeight, "semanticWeight": e.SemanticWeight,
			"exactMatchBoost": e.ExactMatchBoost, "candidatePool": e.CandidatePool, "semanticTopK": e.SemanticTopK,
			"maxCosineDistance": e.MaxCosineDistance, "embeddingModel": e.EmbeddingModel, "embeddingDimension": e.EmbeddingDimension,
			"formatVersion": e.FormatVersion, "paramsVersion": e.FusionParamsVersion(),
		},
		Baseline: make(map[string]CategoryMetrics), Hybrid: make(map[string]CategoryMetrics),
		SemCountDistribution: make(map[string]int),
	}
	qrelsByQuery := make(map[string]map[string]int)
	for _, j := range assets.Qrels {
		if qrelsByQuery[j.QueryID] == nil {
			qrelsByQuery[j.QueryID] = make(map[string]int)
		}
		qrelsByQuery[j.QueryID][j.PostID] = j.Grade
	}
	if err := cache.preloadDocuments(ctx, assets.Corpus); err != nil {
		return report, err
	}
	var splitQueries []EvalQuery
	for _, q := range assets.Queries {
		if split == "" || q.Split == split {
			splitQueries = append(splitQueries, q)
		}
	}
	if err := cache.preloadQueries(ctx, splitQueries); err != nil {
		return report, err
	}
	type accum struct {
		n, ndcg10, ndcg20, recall50, mrr10                        float64
		zero, nonDegraded, exactN, garbageBad, garbageN, semCount float64
	}
	baseAcc := make(map[string]*accum)
	hybAcc := make(map[string]*accum)
	get := func(m map[string]*accum, k string) *accum {
		if m[k] == nil {
			m[k] = &accum{}
		}
		return m[k]
	}
	for _, q := range assets.Queries {
		if split != "" && q.Split != split {
			continue
		}
		qrels := qrelsByQuery[q.ID]
		baseIDs := LiteralBaseline(assets.Corpus, q.Text, "", "relevance")
		hyb, err := HybridOffline(ctx, assets.Corpus, q.Text, "", cache, e)
		if err != nil {
			return report, err
		}
		for name, ids := range map[string][]string{"baseline": baseIDs, "hybrid": hyb.IDs} {
			var m map[string]*accum
			if name == "baseline" {
				m = baseAcc
			} else {
				m = hybAcc
			}
			byCat := get(m, q.Category)
			overall := get(m, "overall")
			for _, a := range []*accum{byCat, overall} {
				a.n++
				a.ndcg10 += NDCGAtK(ids, qrels, 10)
				a.ndcg20 += NDCGAtK(ids, qrels, 20)
				a.recall50 += RecallAtK(ids, qrels, 50)
				a.mrr10 += MRRAtK(ids, qrels, 10)
				if len(ids) == 0 {
					a.zero++
				}
				if q.Category == "exact" || q.Category == "identifier" {
					a.exactN++
					baseNDCG := NDCGAtK(baseIDs, qrels, 10)
					if NDCGAtK(ids, qrels, 10) >= baseNDCG-1e-9 {
						a.nonDegraded++
					}
				}
				if q.Category == "garbage" {
					a.garbageN++
					irrelevant := 0
					for i, id := range ids {
						if i >= 10 {
							break
						}
						if qrels[id] == 0 {
							irrelevant++
						}
					}
					if irrelevant >= 3 {
						a.garbageBad++
					}
				}
				if name == "hybrid" {
					a.semCount += float64(hyb.SemCount)
				}
			}
			if name == "hybrid" {
				bucket := fmt.Sprintf("%d", hyb.SemCount/10*10)
				report.SemCountDistribution[bucket]++
			}
		}
	}
	convert := func(m map[string]*accum) map[string]CategoryMetrics {
		out := make(map[string]CategoryMetrics, len(m))
		for k, a := range m {
			if a.n == 0 {
				continue
			}
			cm := CategoryMetrics{Queries: int(a.n), NDCGAt10: a.ndcg10 / a.n, NDCGAt20: a.ndcg20 / a.n, RecallAt50: a.recall50 / a.n, MRRAt10: a.mrr10 / a.n, ZeroResultRate: a.zero / a.n}
			if a.exactN > 0 {
				cm.ExactNonDegraded = a.nonDegraded / a.exactN
			}
			if a.garbageN > 0 {
				cm.GarbageBadRate = a.garbageBad / a.garbageN
			}
			if a.semCount > 0 {
				cm.SemCountMean = a.semCount / a.n
			}
			out[k] = cm
		}
		return out
	}
	report.Baseline = convert(baseAcc)
	report.Hybrid = convert(hybAcc)
	report.BaselineOverall = report.Baseline["overall"]
	report.HybridOverall = report.Hybrid["overall"]
	if includeANN {
		annRecall, err := EvaluateANNRecallWithCache(ctx, assets, cache, e)
		if err != nil {
			return report, err
		}
		report.ANNRecallAt50 = annRecall
	}
	return report, nil
}

// ExactTopK returns the exact nearest K vectors by cosine distance.
func ExactTopK(query []float32, vectors [][]float32, k int) ([]int, error) {
	if k <= 0 {
		return nil, nil
	}
	type scored struct {
		idx  int
		dist float64
	}
	out := make([]scored, 0, len(vectors))
	for i, v := range vectors {
		d, err := CosineDistance(query, v)
		if err != nil {
			return nil, err
		}
		out = append(out, scored{i, d})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].dist != out[j].dist {
			return out[i].dist < out[j].dist
		}
		return out[i].idx < out[j].idx
	})
	if len(out) > k {
		out = out[:k]
	}
	ids := make([]int, len(out))
	for i, s := range out {
		ids[i] = s.idx
	}
	return ids, nil
}

// EvaluateANNRecall computes mean ANN Recall@50 over the fixed query set using
// the production LSH projection (ANNIndex.TopK has no full-scan fallback).
func EvaluateANNRecall(ctx context.Context, assets EvalAssets, client EmbeddingClient, cfg Config) (float64, error) {
	cache := NewEvalEmbeddingCache(client, cfg)
	return EvaluateANNRecallWithCache(ctx, assets, cache, cfg)
}

// EvaluateANNRecallWithCache reuses cached document/query embeddings. The
// corpus and query text are identical to EvaluateANNRecall.
func EvaluateANNRecallWithCache(ctx context.Context, assets EvalAssets, cache *EvalEmbeddingCache, cfg Config) (float64, error) {
	if err := cache.preloadDocuments(ctx, assets.Corpus); err != nil {
		return 0, err
	}
	if err := cache.preloadQueries(ctx, assets.Queries); err != nil {
		return 0, err
	}
	vectors := make([][]float32, 0, len(assets.Corpus))
	ids := make([]string, 0, len(assets.Corpus))
	for _, d := range assets.Corpus {
		v, err := cache.documentVector(ctx, d)
		if err != nil {
			return 0, err
		}
		vectors = append(vectors, v)
		ids = append(ids, d.PostID)
	}
	index := BuildANNIndex(ids, vectors)
	return annRecallForQueries(ctx, func(ctx context.Context, text string) ([]float32, error) {
		return cache.queryVector(ctx, text)
	}, index, vectors, queryTexts(assets.Queries))
}

func queryTexts(queries []EvalQuery) []string {
	out := make([]string, len(queries))
	for i, q := range queries {
		out[i] = NormalizeQuery(q.Text)
	}
	return out
}

func annRecallForQueries(ctx context.Context, queryVector func(context.Context, string) ([]float32, error), index *ANNIndex, vectors [][]float32, queries []string) (float64, error) {
	if len(vectors) == 0 || len(queries) == 0 {
		return 0, nil
	}
	norms := make([]float64, len(vectors))
	for i, v := range vectors {
		var n float64
		for _, x := range v {
			n += float64(x) * float64(x)
		}
		norms[i] = math.Sqrt(n)
	}
	var sum float64
	n := 0
	for _, query := range queries {
		qvec, err := queryVector(ctx, query)
		if err != nil {
			return 0, err
		}
		exact := exactTopKFast(qvec, vectors, norms, 50)
		if len(exact) == 0 {
			continue
		}
		approx := index.TopK(qvec, 50, 2.0)
		set := make(map[int]bool, len(approx))
		for _, r := range approx {
			set[r.Index] = true
		}
		found := 0
		for _, id := range exact {
			if set[id] {
				found++
			}
		}
		sum += float64(found) / float64(len(exact))
		n++
	}
	if n == 0 {
		return 0, nil
	}
	return sum / float64(n), nil
}

func exactTopKFast(query []float32, vectors [][]float32, norms []float64, k int) []int {
	if k <= 0 || len(vectors) == 0 || len(query) == 0 {
		return nil
	}
	var qnorm float64
	for _, x := range query {
		qnorm += float64(x) * float64(x)
	}
	qnorm = math.Sqrt(qnorm)
	if qnorm == 0 {
		return nil
	}
	type scored struct {
		idx  int
		dist float64
	}
	all := make([]scored, 0, len(vectors))
	for i, v := range vectors {
		if len(v) != len(query) || norms[i] == 0 {
			continue
		}
		var dot float64
		for j, x := range v {
			dot += float64(x) * float64(query[j])
		}
		sim := dot / (norms[i] * qnorm)
		if sim > 1 {
			sim = 1
		}
		if sim < -1 {
			sim = -1
		}
		all = append(all, scored{i, 1 - sim})
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].dist != all[j].dist {
			return all[i].dist < all[j].dist
		}
		return all[i].idx < all[j].idx
	})
	if len(all) > k {
		all = all[:k]
	}
	out := make([]int, len(all))
	for i, s := range all {
		out[i] = s.idx
	}
	return out
}

// EvaluateANNRecallLarge measures the production LSH projection at large
// synthetic scale (default 100k). Vectors are local deterministic mock
// embeddings; this measures index recall only, not real-model relevance.
func EvaluateANNRecallLarge(ctx context.Context, client EmbeddingClient, cfg Config, docs, queryCount int, seed int64) (float64, int, error) {
	if docs <= 0 {
		docs = 100000
	}
	if queryCount <= 0 {
		queryCount = 12
	}
	if seed == 0 {
		seed = 20261222
	}
	e := cfg.Effective()
	corpus := GenerateSyntheticCorpus(docs, seed)
	vectors := make([][]float32, len(corpus))
	ids := make([]string, len(corpus))
	const chunk = 512
	for start := 0; start < len(corpus); start += chunk {
		end := start + chunk
		if end > len(corpus) {
			end = len(corpus)
		}
		texts := make([]string, end-start)
		for i := start; i < end; i++ {
			d := corpus[i]
			texts[i-start], _ = CanonicalDocument(d.Title, d.Body, d.Tags, e.FormatVersion, e.MaxDocumentCodePoints)
			ids[i] = d.PostID
		}
		vs, err := client.Embed(ctx, texts)
		if err != nil || len(vs) != end-start {
			if err != nil {
				return 0, docs, err
			}
			return 0, docs, ErrEmbeddingInvalid
		}
		for i := start; i < end; i++ {
			vectors[i] = vs[i-start]
		}
	}
	index := BuildANNIndex(ids, vectors)
	recall, err := annRecallForQueries(ctx, func(ctx context.Context, text string) ([]float32, error) {
		vs, err := client.Embed(ctx, []string{text})
		if err != nil {
			return nil, err
		}
		if len(vs) != 1 {
			return nil, ErrEmbeddingInvalid
		}
		return vs[0], nil
	}, index, vectors, syntheticRecallQueries(corpus, queryCount))
	return recall, docs, err
}

func syntheticRecallQueries(corpus []EvalDocument, queryCount int) []string {
	if len(corpus) == 0 || queryCount <= 0 {
		return nil
	}
	queries := make([]string, 0, queryCount)
	for i := 0; i < queryCount; i++ {
		d := corpus[(i*7919)%len(corpus)]
		switch i % 3 {
		case 0:
			queries = append(queries, NormalizeQuery(d.Title))
		case 1:
			queries = append(queries, NormalizeQuery(perfTopics[i%len(perfTopics)]+" "+perfTopics[(i*7)%len(perfTopics)]))
		default:
			queries = append(queries, NormalizeQuery("图书馆 自习 复习 "+perfTopics[i%len(perfTopics)]))
		}
	}
	return queries
}

// identifierKeyword recognizes code/number queries with a digit or uppercase
// code marker; plain lowercase English words are not treated as identifiers.
func identifierKeyword(keyword string) bool {
	if keyword == "" {
		return false
	}
	hasDigit, hasUpper := false, false
	for _, r := range keyword {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= 'a' && r <= 'z':
		case r == '-', r == '_':
		default:
			return false
		}
	}
	return hasDigit || hasUpper
}
