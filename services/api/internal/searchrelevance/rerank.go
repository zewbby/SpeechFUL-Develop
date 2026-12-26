package searchrelevance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	RerankStatusOK      = "ok"
	RerankStatusTimeout = "timeout"
	RerankStatusError   = "error"
	RerankStatusInvalid = "invalid"
	RerankStatusCircuit = "circuit_open"
	RerankStatusSkipped = "skipped"
	RerankStatusBudget  = "budget_rejected"
)

var (
	ErrRerankTimeout  = errors.New("reranker timeout")
	ErrRerankUpstream = errors.New("reranker upstream failure")
	ErrRerankInvalid  = errors.New("reranker invalid response")
	ErrRerankCircuit  = errors.New("reranker circuit open")
)

// RerankCandidate is one bounded candidate sent to the cross-encoder seam.
// Body is a snippet, never the full stored post body when the caller honors
// the documented snippet bound.
type RerankCandidate struct {
	PostID      string    `json:"id"`
	Title       string    `json:"title"`
	Tags        []string  `json:"tags,omitempty"`
	Body        string    `json:"body"`
	ChannelID   string    `json:"channelId,omitempty"`
	PublishedAt time.Time `json:"publishedAt,omitempty"`
	Exact       bool      `json:"exact,omitempty"`
}

// RerankRequest carries the original query analysis and candidate documents.
type RerankRequest struct {
	Query      QueryAnalysis
	Candidates []RerankCandidate
	Model      string
	AccountID  string
}

// RerankResult is the model score for one candidate (higher is more relevant).
type RerankResult struct {
	PostID string  `json:"postId"`
	Index  int     `json:"index"`
	Score  float64 `json:"score"`
}

// Reranker is the cross-encoder adapter seam. Implementations must respect
// ctx cancellation and never log query or document text.
type Reranker interface {
	Rerank(ctx context.Context, req RerankRequest) ([]RerankResult, error)
	Name() string
}

// LocalReranker is a deterministic local stub cross-encoder. It combines
// lexical/phrase overlap with structured constraints, negation penalties,
// dictionary/expansion matches, pinyin matches and intent hints. It performs
// no network I/O and is explicitly not a neural model; it exists so ranking,
// timeout/fallback and evaluation plumbing can be validated locally.
type LocalReranker struct {
	model string
}

func NewLocalReranker(model string) *LocalReranker {
	if model == "" || model == "http" {
		model = "local-cross-encoder-stub-v1"
	}
	return &LocalReranker{model: model}
}
func (l *LocalReranker) Name() string { return l.model }

func (l *LocalReranker) Rerank(ctx context.Context, req RerankRequest) ([]RerankResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]RerankResult, 0, len(req.Candidates))
	for i, cand := range req.Candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		score := localRerankScore(req.Query, cand)
		out = append(out, RerankResult{PostID: cand.PostID, Index: i, Score: score})
	}
	return out, nil
}

// localRerankScore is exported for deterministic unit/eval testing.
func localRerankScore(a QueryAnalysis, cand RerankCandidate) float64 {
	title := normalizePhase2(cand.Title)
	body := normalizePhase2(cand.Body)
	tags := make([]string, 0, len(cand.Tags))
	for _, t := range cand.Tags {
		tags = append(tags, normalizePhase2(t))
	}
	all := title + " " + strings.Join(tags, " ") + " " + body
	score := 0.0
	q := a.Normalized
	lit := normalizePhase2(a.LiteralKeyword)
	if lit == "" {
		lit = q
	}
	if lit != "" {
		if title == lit {
			score += 3.5
		} else if strings.Contains(title, lit) {
			score += 2.4
		}
		for _, tag := range tags {
			if tag == lit {
				score += 2.2
				break
			} else if strings.Contains(tag, lit) {
				score += 1.6
				break
			}
		}
		if strings.Contains(body, lit) {
			score += 1.0
		}
	}
	if a.QuotedPhrase != "" {
		if strings.Contains(title, a.QuotedPhrase) {
			score += 1.5
		} else if strings.Contains(body, a.QuotedPhrase) {
			score += 0.5
		}
	}
	// Dictionary match terms and bounded expansions.
	negTerms := make([]string, 0, len(a.Negations))
	for _, neg := range a.Negations {
		term := normalizePhase2(neg.Term)
		if term == "" {
			term = neg.Normalized
		}
		if term != "" {
			negTerms = append(negTerms, term)
		}
	}
	isNegatedValue := func(v string) bool {
		v = normalizePhase2(v)
		for _, neg := range negTerms {
			if v == neg {
				return true
			}
		}
		return false
	}
	negatesBigram := func(bg string) bool {
		for _, neg := range negTerms {
			if strings.Contains(neg, bg) || strings.Contains(bg, neg) {
				return true
			}
		}
		return false
	}
	seenTerm := map[string]bool{}
	addTerm := func(term string, w float64) {
		term = normalizePhase2(term)
		if term == "" || len([]rune(term)) < 2 || seenTerm[term] || isNegatedValue(term) {
			return
		}
		seenTerm[term] = true
		if strings.Contains(title, term) {
			score += 0.9 * w
		} else if tagsContain(tags, term) {
			score += 0.65 * w
		} else if strings.Contains(body, term) {
			score += 0.35 * w
		}
	}
	for _, m := range a.DictionaryMatches {
		addTerm(m.Term, 1.0)
		addTerm(m.Entry.Standard, 0.9)
		for _, alias := range m.Entry.Aliases {
			addTerm(alias, 0.7)
		}
	}
	for _, e := range a.Expansions {
		addTerm(e.Term, e.Weight/0.45)
	}
	for _, term := range a.SuggestedTerms {
		addTerm(term, 0.9)
	}
	// Pinyin/typo supplementary: compare document pinyin fields.
	if len(a.PinyinTokens) > 0 {
		docPy := PinyinFull(cand.Title + " " + strings.Join(cand.Tags, " ") + " " + a.PinyinBodyHint(cand.Body))
		docInit := PinyinInitials(cand.Title + " " + strings.Join(cand.Tags, " "))
		compactQuery := strings.Join(a.PinyinTokens, "")
		if len(compactQuery) >= 3 && strings.Contains(docPy, compactQuery) {
			score += 2.2
		} else if len(docInit) >= 2 && strings.Contains(docInit, compactQuery) {
			score += 1.2
		}
	}
	// CJK bigram overlap (stop characters filtered) for natural-language queries.
	bigrams := queryBigrams(q)
	if len(bigrams) > 0 {
		titleBig := float64(0)
		bodyBig := float64(0)
		for bg := range bigrams {
			if negatesBigram(bg) {
				continue
			}
			if strings.Contains(title, bg) {
				titleBig += 0.5
			} else if strings.Contains(body, bg) {
				bodyBig += 0.18
			}
		}
		score += math.Min(2.0, titleBig) + math.Min(1.2, bodyBig)
	}
	// Structured constraint satisfaction.
	docStatuses := StatusTagsFromText(all)
	docConditions := ConditionsFromText(all)
	docCodes := CourseCodesFromText(all)
	docPrice, docHasPrice := PriceFromText(body)
	for _, tag := range a.Structured.Tags {
		// A negated attribute/entity is an exclusion condition, never a
		// positive matching constraint.
		if idx := strings.Index(tag, ":"); idx >= 0 {
			val := tag[idx+1:]
			if eq := strings.Index(val, "="); eq >= 0 {
				val = val[:eq]
			}
			if isNegatedValue(val) {
				continue
			}
		}
		switch {
		case strings.HasPrefix(tag, "price:"):
			var bound float64
			isMax := strings.HasPrefix(tag, "price:max=")
			fmt.Sscanf(strings.TrimPrefix(strings.TrimPrefix(tag, "price:max="), "price:min="), "%f", &bound)
			if docHasPrice {
				if isMax {
					if docPrice <= bound+1e-9 {
						score += 1.2
					} else {
						score -= 0.9
					}
				} else if docPrice >= bound-1e-9 {
					score += 0.9
				} else {
					score -= 0.4
				}
			}
		case strings.HasPrefix(tag, "grade:"):
			v := strings.TrimPrefix(tag, "grade:")
			if strings.Contains(all, strings.ToLower(v)) {
				score += 1.1
			}
		case strings.HasPrefix(tag, "semester:"):
			v := strings.TrimPrefix(tag, "semester:")
			for _, term := range semesterTerms(v) {
				if strings.Contains(all, term) {
					score += 0.9
					break
				}
			}
		case strings.HasPrefix(tag, "condition:"):
			v := strings.TrimPrefix(tag, "condition:")
			if containsString(docConditions, v) || containsConditionTerm(all, v) {
				score += 1.1
			}
		case strings.HasPrefix(tag, "status:"):
			v := strings.TrimPrefix(tag, "status:")
			if containsString(docStatuses, v) {
				score += 0.9
			} else if v == "已售" || v == "已解决" || v == "已过期" {
				score -= 0.3
			}
		case strings.HasPrefix(tag, "time:"):
			v := strings.TrimPrefix(tag, "time:")
			if strings.Contains(all, strings.ToLower(v)) {
				score += 0.7
			}
		case strings.HasPrefix(tag, "building:"):
			v := strings.TrimPrefix(tag, "building:")
			if strings.Contains(all, strings.ToLower(v)) || dormMatches(all, v) {
				score += 1.4
			}
		case strings.HasPrefix(tag, "course_code:"):
			v := strings.TrimPrefix(tag, "course_code:")
			if containsString(docCodes, v) || strings.Contains(all, strings.ToLower(v)) {
				score += 2.4
			}
		case strings.HasPrefix(tag, "identifier:"):
			v := strings.ToLower(strings.TrimPrefix(tag, "identifier:"))
			if strings.Contains(all, v) {
				score += 2.8
			}
		}
	}
	// Negation penalties: negated attributes/statuses/entities strongly reduce
	// the candidate score; this is rule based and independent of embeddings.
	for _, neg := range a.Negations {
		match := false
		term := neg.Normalized
		if term == "" {
			term = normalizePhase2(neg.Term)
		}
		if containsConditionTerm(all, term) || containsStatusTerm(all, docStatuses, term) || strings.Contains(all, term) {
			match = true
		}
		if !match {
			if e, ok := DefaultDictionary().Entry(neg.Term); ok {
				for _, t := range append([]string{e.Standard}, e.Aliases...) {
					if strings.Contains(all, normalizePhase2(t)) {
						match = true
						break
					}
				}
			}
		}
		if match {
			score -= 3.0
		}
	}
	// Intent hint (small tie-breaker only).
	switch a.Intent {
	case IntentLostFound:
		for _, cue := range []string{"失物招领", "丢失", "捡到", "认领", "寻物"} {
			if strings.Contains(all, cue) {
				score += 0.5
				break
			}
		}
	case IntentCarpool:
		for _, cue := range []string{"拼车", "顺风车", "搭车"} {
			if strings.Contains(all, cue) {
				score += 0.5
				break
			}
		}
	case IntentTeam:
		for _, cue := range []string{"组队", "约球", "三缺一", "搭子", "缺人"} {
			if strings.Contains(all, cue) {
				score += 0.5
				break
			}
		}
	case IntentBuy, IntentSell:
		for _, cue := range []string{"出售", "转让", "出个", "闲置", "自提", "价格"} {
			if strings.Contains(all, cue) {
				score += 0.2
				break
			}
		}
	}
	// The stub must be deterministic and finite even for pathological input.
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return 0
	}
	return math.Round(score*1e6) / 1e6
}

// PinyinBodyHint bounds body pinyin hint computation to a short prefix so a
// long body does not dominate local rerank latency.
func (a QueryAnalysis) PinyinBodyHint(body string) string {
	r := []rune(body)
	if len(r) > 64 {
		body = string(r[:64])
	}
	return body
}

func tagsContain(tags []string, term string) bool {
	for _, t := range tags {
		if strings.Contains(t, term) {
			return true
		}
	}
	return false
}

func containsString(items []string, v string) bool {
	for _, x := range items {
		if x == v {
			return true
		}
	}
	return false
}

func containsConditionTerm(text, canonical string) bool {
	for term, canon := range conditionLexicon {
		if canon == canonical && strings.Contains(text, term) {
			return true
		}
	}
	return false
}

func containsStatusTerm(text string, statuses []string, canonical string) bool {
	if containsString(statuses, canonical) {
		return true
	}
	for term, canon := range statusLexicon {
		if canon == canonical && strings.Contains(text, term) {
			return true
		}
	}
	return false
}

func semesterTerms(canonical string) []string {
	switch canonical {
	case "上":
		return []string{"上学期", "上半学期", "第一学期"}
	case "下":
		return []string{"下学期", "下半学期", "第二学期"}
	case "春季":
		return []string{"春季学期", "春季"}
	case "秋季":
		return []string{"秋季学期", "秋季"}
	}
	return []string{canonical}
}

func dormMatches(text, canonical string) bool {
	// canonical is "3舍" or "12号楼"; accept common surface variants.
	idx := strings.IndexAny(canonical, "舍号")
	if idx <= 0 {
		return false
	}
	num := canonical[:idx]
	if len(num) == 0 {
		return false
	}
	for _, suffix := range []string{"舍", "栋", "号楼", "号宿舍楼", "号公寓"} {
		if strings.Contains(text, num+suffix) {
			return true
		}
	}
	return false
}

func queryBigrams(q string) map[string]bool {
	runes := []rune(q)
	out := map[string]bool{}
	for i := 0; i+1 < len(runes); i++ {
		a, b := runes[i], runes[i+1]
		if !isHanRune(a) || !isHanRune(b) {
			continue
		}
		if isStopHan(a) || isStopHan(b) {
			continue
		}
		out[string([]rune{a, b})] = true
		if len(out) >= 48 {
			break
		}
	}
	return out
}

func isStopHan(r rune) bool {
	switch r {
	case '的', '了', '吗', '呢', '吧', '啊', '呀', '哦', '有', '没', '不', '要', '是', '我', '你', '他', '她', '它', '们', '在', '去', '到', '和', '与', '从', '个', '一', '这', '那', '哪', '谁', '什', '么', '怎', '请', '问', '想', '求', '收', '出', '卖', '买', '台', '件', '本', '辆', '张', '人':
		return true
	}
	return false
}

// HTTPReranker calls a local self-hosted or hosted cross-encoder endpoint with
// a simple documents/query JSON contract. It never sends credentials in errors
// or logs. Only https (or loopback http for local deployments) is accepted.
type HTTPReranker struct {
	endpoint string
	model    string
	apiKey   string
	client   *http.Client
}

type HTTPRerankConfig struct {
	Endpoint string
	Model    string
	APIKey   string
	Timeout  time.Duration
}

type httpRerankRequest struct {
	Model     string               `json:"model"`
	Query     string               `json:"query"`
	Documents []httpRerankDocument `json:"documents"`
	TopN      int                  `json:"top_n,omitempty"`
}

type httpRerankDocument struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Tags  []string `json:"tags,omitempty"`
	Body  string   `json:"body"`
}

type httpRerankResponse struct {
	Results []struct {
		Index          *int     `json:"index,omitempty"`
		ID             string   `json:"id,omitempty"`
		RelevanceScore *float64 `json:"relevance_score,omitempty"`
		Score          *float64 `json:"score,omitempty"`
	} `json:"results,omitempty"`
	Data []struct {
		Index *int     `json:"index,omitempty"`
		ID    string   `json:"id,omitempty"`
		Score *float64 `json:"relevance_score,omitempty"`
		Value *float64 `json:"score,omitempty"`
	} `json:"data,omitempty"`
}

func NewHTTPReranker(cfg HTTPRerankConfig) (*HTTPReranker, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"))) {
		return nil, fmt.Errorf("%w: rerank endpoint must be https (or loopback http for local models)", ErrInvalidConfig)
	}
	if cfg.Model == "" {
		cfg.Model = "cross-encoder-local"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 120 * time.Millisecond
	}
	if len(cfg.APIKey) > 4096 {
		return nil, fmt.Errorf("%w: rerank api key", ErrInvalidConfig)
	}
	return &HTTPReranker{
		endpoint: strings.TrimRight(u.String(), "/"), model: cfg.Model, apiKey: cfg.APIKey,
		client: &http.Client{Timeout: cfg.Timeout},
	}, nil
}
func (h *HTTPReranker) Name() string { return h.model }

func (h *HTTPReranker) Rerank(ctx context.Context, req RerankRequest) ([]RerankResult, error) {
	if len(req.Candidates) == 0 {
		return []RerankResult{}, nil
	}
	docs := make([]httpRerankDocument, 0, len(req.Candidates))
	for _, c := range req.Candidates {
		body := []rune(c.Body)
		if len(body) > 400 {
			c.Body = string(body[:400])
		}
		docs = append(docs, httpRerankDocument{ID: c.PostID, Title: c.Title, Tags: c.Tags, Body: c.Body})
	}
	query := req.Query.Original
	if query == "" {
		query = req.Query.Normalized
	}
	payload, err := json.Marshal(httpRerankRequest{Model: h.model, Query: query, Documents: docs})
	if err != nil {
		return nil, ErrRerankInvalid
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, ErrRerankUpstream
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if h.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+h.apiKey)
	}
	resp, err := h.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, ErrRerankTimeout
		}
		return nil, ErrRerankUpstream
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, ErrRerankUpstream
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: status %d", ErrRerankUpstream, resp.StatusCode)
	}
	var decoded httpRerankResponse
	if err = json.Unmarshal(raw, &decoded); err != nil {
		return nil, ErrRerankInvalid
	}
	type item struct {
		idx   int
		id    string
		score float64
		has   bool
	}
	var rawItems []item
	for _, r := range decoded.Results {
		sc := r.RelevanceScore
		if sc == nil {
			sc = r.Score
		}
		if sc == nil {
			return nil, ErrRerankInvalid
		}
		idx := -1
		if r.Index != nil {
			idx = *r.Index
		}
		rawItems = append(rawItems, item{idx: idx, id: r.ID, score: *sc, has: true})
	}
	for _, r := range decoded.Data {
		sc := r.Score
		if sc == nil {
			sc = r.Value
		}
		if sc == nil {
			return nil, ErrRerankInvalid
		}
		idx := -1
		if r.Index != nil {
			idx = *r.Index
		}
		rawItems = append(rawItems, item{idx: idx, id: r.ID, score: *sc, has: true})
	}
	if len(rawItems) != len(req.Candidates) {
		return nil, ErrRerankInvalid
	}
	seen := make([]bool, len(req.Candidates))
	out := make([]RerankResult, 0, len(req.Candidates))
	for _, it := range rawItems {
		if !it.has || math.IsNaN(it.score) || math.IsInf(it.score, 0) {
			return nil, ErrRerankInvalid
		}
		idx := it.idx
		if idx < 0 && it.id != "" {
			for i, c := range req.Candidates {
				if c.PostID == it.id {
					idx = i
					break
				}
			}
		}
		if idx < 0 || idx >= len(req.Candidates) || seen[idx] {
			return nil, ErrRerankInvalid
		}
		seen[idx] = true
		out = append(out, RerankResult{PostID: req.Candidates[idx].PostID, Index: idx, Score: it.score})
	}
	for _, ok := range seen {
		if !ok {
			return nil, ErrRerankInvalid
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out, nil
}

// RerankOutput is the observable outcome of one rerank attempt.
type RerankOutput struct {
	Results    map[string]float64
	Normalized map[string]float64
	Status     string
	Reason     string
	Latency    time.Duration
	CacheHit   bool
	Client     string
}

type rerankCacheEntry struct {
	key     string
	expires time.Time
	scores  map[string]float64
}
type rerankFlight struct {
	done chan struct{}
	out  RerankOutput
}

// RerankerService wraps a reranker with hard timeout, bounded cache, breaker
// and metrics. Any failure returns a non-OK status and the caller keeps the
// pre-rerank ordering; search never fails because rerank failed.
type RerankerService struct {
	cfg     Config
	client  Reranker
	breaker *CircuitBreaker
	budget  *Budget
	metrics *Metrics

	mu         sync.Mutex
	cache      map[string]rerankCacheEntry
	cacheOrder []string
	inflight   map[string]*rerankFlight
	now        func() time.Time
}

func NewRerankerService(cfg Config, client Reranker, metrics *Metrics) (*RerankerService, error) {
	e := cfg.Effective()
	if !e.RerankEnabled {
		return &RerankerService{cfg: e, metrics: metrics, cache: map[string]rerankCacheEntry{}}, nil
	}
	if client == nil {
		var err error
		client, err = NewRerankerForConfig(e, e.RerankAPIKey)
		if err != nil {
			return nil, err
		}
	}
	if metrics == nil {
		metrics = NewMetrics()
	}
	s := &RerankerService{
		cfg: e, client: client, metrics: metrics,
		breaker: NewCircuitBreaker(BreakerConfig{
			ConsecutiveFailures: e.BreakerFailureThreshold, Window: e.BreakerWindow(),
			FailureRate: e.BreakerFailureRate, MinSamples: e.BreakerMinSamples, OpenDuration: e.BreakerOpen(),
		}),
		budget: NewBudget(e.RerankGlobalQPS, e.RerankAccountQPS, e.RerankMaxInFlight),
		cache:  make(map[string]rerankCacheEntry), inflight: make(map[string]*rerankFlight),
		now: time.Now,
	}
	s.breaker.SetOnTransition(func(from, to BreakerState) {
		if s.metrics != nil {
			s.metrics.RecordRerankBreaker(string(to))
		}
	})
	return s, nil
}

// NewRerankerForConfig builds the configured local stub or HTTP reranker.
func NewRerankerForConfig(cfg Config, apiKey string) (Reranker, error) {
	e := cfg.Effective()
	switch e.RerankClient {
	case "http":
		return NewHTTPReranker(HTTPRerankConfig{Endpoint: e.RerankEndpoint, Model: e.RerankModel, APIKey: apiKey, Timeout: e.RerankTimeout()})
	case "local", "":
		return NewLocalReranker(e.RerankModel), nil
	default:
		return nil, fmt.Errorf("%w: rerankClient", ErrInvalidConfig)
	}
}

func (s *RerankerService) Enabled() bool {
	return s != nil && s.cfg.RerankEnabled && s.client != nil
}
func (s *RerankerService) ClientName() string {
	if s == nil || s.client == nil {
		return ""
	}
	return s.client.Name()
}
func (s *RerankerService) BreakerState() string {
	if s == nil || s.breaker == nil {
		return ""
	}
	return string(s.breaker.State())
}

// ClearCache drops cached rerank scores (used when the runtime dictionary
// snapshot changes; cache keys also include the dictionary digest).
func (s *RerankerService) ClearCache() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cache = make(map[string]rerankCacheEntry)
	s.cacheOrder = nil
	s.mu.Unlock()
}

func (s *RerankerService) BudgetSnapshot() BudgetSnapshot {
	if s == nil || s.budget == nil {
		return BudgetSnapshot{}
	}
	return s.budget.Snapshot()
}

// QueryAnalysisFingerprint exposes the deterministic analysis fingerprint for
// cache keys and cursor ranking bindings.
func QueryAnalysisFingerprint(a QueryAnalysis) string { return queryAnalysisFingerprint(a) }

func queryAnalysisFingerprint(a QueryAnalysis) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "dv=%s\x1fdg=%s\x1froute=%s\x1fintent=%s\x1fq=%s\x1flit=%s\x1fphrase=%s",
		a.DictionaryVersion, a.DictionaryDigest, a.Route, a.Intent, a.Normalized, a.LiteralKeyword, a.QuotedPhrase)
	for _, tag := range a.Structured.Tags {
		_, _ = fmt.Fprintf(h, "\x1ft=%s", tag)
	}
	for _, neg := range a.Negations {
		_, _ = fmt.Fprintf(h, "\x1fn=%s", neg.Normalized)
	}
	for _, ex := range a.Expansions {
		_, _ = fmt.Fprintf(h, "\x1fe=%s:%.6f:%s", ex.Term, ex.Weight, ex.Source)
	}
	for _, tok := range a.PinyinTokens {
		_, _ = fmt.Fprintf(h, "\x1fp=%s", tok)
	}
	for _, s := range a.SuggestedTerms {
		_, _ = fmt.Fprintf(h, "\x1fs=%s", s)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func rerankCacheKey(model string, req RerankRequest) (string, string) {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x1f%s\x1f%s\x1f%d\x1fa=%s", model, req.Query.Normalized, req.Query.LiteralKeyword, len(req.Candidates), queryAnalysisFingerprint(req.Query))
	for _, c := range req.Candidates {
		_, _ = fmt.Fprintf(h, "\x1e%s\x1f%s\x1f%s\x1f%s", c.PostID, normalizePhase2(c.Title), strings.Join(c.Tags, ","), normalizePhase2(c.Body))
	}
	key := hex.EncodeToString(h.Sum(nil))
	short := key[:16]
	return key, short
}

// Rerank runs one bounded cross-encoder pass. It returns Status=skipped when
// disabled or there are no candidates. Callers must treat every non-ok status
// as "keep pre-rerank ordering".
func (s *RerankerService) Rerank(ctx context.Context, req RerankRequest) RerankOutput {
	out := RerankOutput{Status: RerankStatusSkipped, Results: map[string]float64{}, Normalized: map[string]float64{}}
	if s == nil || !s.Enabled() || len(req.Candidates) == 0 {
		return out
	}
	out.Client = s.client.Name()
	start := s.now()
	key, short := rerankCacheKey(s.client.Name(), req)
	// Cache lookup (never caches failures).
	s.mu.Lock()
	if entry, ok := s.cache[key]; ok {
		if s.now().Before(entry.expires) {
			scores := cloneScoreMap(entry.scores)
			s.mu.Unlock()
			out.Results = scores
			out.Normalized = normalizeRerankScores(scores)
			out.Status = RerankStatusOK
			out.CacheHit = true
			out.Latency = s.now().Sub(start)
			if s.metrics != nil {
				s.metrics.RecordRerank(RerankStatusOK, out.Latency, true)
			}
			return out
		}
		delete(s.cache, key)
	}
	// Singleflight on identical concurrent requests.
	if flight, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		select {
		case <-flight.done:
			out = flight.out
			out.CacheHit = true
			out.Latency = s.now().Sub(start)
			return out
		case <-ctx.Done():
			out.Status = RerankStatusTimeout
			out.Reason = "rerank_timeout"
			out.Latency = s.now().Sub(start)
			return out
		}
	}
	flight := &rerankFlight{done: make(chan struct{})}
	s.inflight[key] = flight
	s.mu.Unlock()

	finalize := func(o RerankOutput) RerankOutput {
		o.Client = s.client.Name()
		o.Latency = s.now().Sub(start)
		flight.out = o
		close(flight.done)
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		return o
	}
	if !s.breaker.Allow() {
		out.Status = RerankStatusCircuit
		out.Reason = "rerank_circuit_open"
		out.Latency = s.now().Sub(start)
		if s.metrics != nil {
			s.metrics.RecordRerank(RerankStatusCircuit, out.Latency, false)
		}
		flight.out = out
		close(flight.done)
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		return out
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		accountID = "anonymous"
	}
	release, ok := func() (func(), bool) {
		if s.budget == nil {
			return func() {}, true
		}
		return s.budget.Acquire(accountID)
	}()
	if !ok {
		s.breaker.ReleaseProbe()
		out.Status = RerankStatusBudget
		out.Reason = "rerank_budget"
		out.Latency = s.now().Sub(start)
		if s.metrics != nil {
			s.metrics.RecordRerank(RerankStatusBudget, out.Latency, false)
		}
		flight.out = out
		close(flight.done)
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		return out
	}
	defer release()
	timeout := s.cfg.RerankTimeout()
	callCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	type callResult struct {
		results []RerankResult
		err     error
	}
	ch := make(chan callResult, 1)
	go func() {
		res, err := s.client.Rerank(callCtx, req)
		ch <- callResult{results: res, err: err}
	}()
	var call callResult
	timedOut := false
	select {
	case call = <-ch:
	case <-callCtx.Done():
		timedOut = true
	case <-ctx.Done():
		timedOut = true
	}
	if timedOut {
		s.breaker.Record(false)
		out.Status = RerankStatusTimeout
		out.Reason = "rerank_timeout"
		if s.metrics != nil {
			s.metrics.RecordRerank(RerankStatusTimeout, s.now().Sub(start), false)
		}
		return finalize(out)
	}
	if call.err != nil {
		s.breaker.Record(false)
		status := RerankStatusError
		reason := "rerank_error"
		if errors.Is(call.err, ErrRerankTimeout) || errors.Is(call.err, context.DeadlineExceeded) {
			status, reason = RerankStatusTimeout, "rerank_timeout"
		} else if errors.Is(call.err, ErrRerankInvalid) {
			status, reason = RerankStatusInvalid, "rerank_invalid"
		} else if errors.Is(errors.Unwrap(call.err), ErrRerankUpstream) || errors.Is(call.err, ErrRerankUpstream) {
			reason = "rerank_upstream"
		}
		out.Status, out.Reason = status, reason
		if s.metrics != nil {
			s.metrics.RecordRerank(status, s.now().Sub(start), false)
		}
		return finalize(out)
	}
	scores := make(map[string]float64, len(req.Candidates))
	seen := make(map[int]bool, len(req.Candidates))
	for _, res := range call.results {
		if res.Index < 0 || res.Index >= len(req.Candidates) || seen[res.Index] || math.IsNaN(res.Score) || math.IsInf(res.Score, 0) {
			s.breaker.Record(false)
			out.Status = RerankStatusInvalid
			out.Reason = "rerank_invalid"
			if s.metrics != nil {
				s.metrics.RecordRerank(RerankStatusInvalid, s.now().Sub(start), false)
			}
			return finalize(out)
		}
		seen[res.Index] = true
		id := req.Candidates[res.Index].PostID
		scores[id] = res.Score
	}
	if len(scores) != len(req.Candidates) {
		s.breaker.Record(false)
		out.Status = RerankStatusInvalid
		out.Reason = "rerank_incomplete"
		if s.metrics != nil {
			s.metrics.RecordRerank(RerankStatusInvalid, s.now().Sub(start), false)
		}
		return finalize(out)
	}
	s.breaker.Record(true)
	out.Results = scores
	out.Normalized = normalizeRerankScores(scores)
	out.Status = RerankStatusOK
	if s.metrics != nil {
		s.metrics.RecordRerankCost(s.cfg.RerankCostPerCall)
	}
	// Cache write with bounded capacity/TTL.
	s.mu.Lock()
	if len(s.cache) >= s.cfg.RerankCacheCapacity {
		// Evict the oldest inserted key deterministically.
		for len(s.cacheOrder) > 0 && len(s.cache) >= s.cfg.RerankCacheCapacity {
			old := s.cacheOrder[0]
			s.cacheOrder = s.cacheOrder[1:]
			delete(s.cache, old)
		}
	}
	s.cache[key] = rerankCacheEntry{key: key, expires: s.now().Add(s.cfg.RerankCacheTTL()), scores: cloneScoreMap(scores)}
	s.cacheOrder = append(s.cacheOrder, key)
	if len(s.cacheOrder) > s.cfg.RerankCacheCapacity*2 {
		s.cacheOrder = s.cacheOrder[len(s.cacheOrder)-s.cfg.RerankCacheCapacity:]
	}
	s.mu.Unlock()
	_ = short
	if s.metrics != nil {
		s.metrics.RecordRerank(RerankStatusOK, s.now().Sub(start), false)
	}
	return finalize(out)
}

func cloneScoreMap(in map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func normalizeRerankScores(scores map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(scores))
	if len(scores) == 0 {
		return out
	}
	minV, maxV := math.Inf(1), math.Inf(-1)
	for _, v := range scores {
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	span := maxV - minV
	for k, v := range scores {
		if span <= 1e-12 {
			out[k] = 0.5
			continue
		}
		out[k] = (v - minV) / span
	}
	return out
}

// RerankTopN returns the bounded number of candidates to rerank.
func (c Config) RerankTopNValue() int { return c.Effective().RerankTopN }

var _ = utf8.RuneCountInString
