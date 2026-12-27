package searchrelevance

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

// fixedPhase2EvalTime is the frozen reference time for phase-two offline
// freshness/ranking evaluation; tests may pass a different time explicitly
// through EvaluatePhase2Options.
var fixedPhase2EvalTime = time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)

type Phase2CategoryMetrics struct {
	Queries               int     `json:"queries"`
	NDCGAt10              float64 `json:"ndcgAt10"`
	NDCGAt20              float64 `json:"ndcgAt20"`
	RecallAt50            float64 `json:"recallAt50"`
	MRRAt10               float64 `json:"mrrAt10"`
	ZeroResultRate        float64 `json:"zeroResultRate"`
	Top10HitRate          float64 `json:"top10HitRate,omitempty"`
	ExactNonDegraded      float64 `json:"exactNonDegraded,omitempty"`
	GarbageBadRate        float64 `json:"garbageBadRate,omitempty"`
	GarbageIrrelevantMean float64 `json:"garbageIrrelevantMean,omitempty"`
	TemplateShareMean     float64 `json:"templateShareMean,omitempty"`
	AuthorShareMean       float64 `json:"authorShareMean,omitempty"`
	TemplateShareMax      float64 `json:"templateShareMax,omitempty"`
	AuthorShareMax        float64 `json:"authorShareMax,omitempty"`
	CoreTargetHitRate     float64 `json:"coreTargetHitRate,omitempty"`
}

type Phase2Acceptance struct {
	ExactIdentifierNonDegraded bool    `json:"exactIdentifierNonDegraded"`
	ConstraintNDCGImprovement  float64 `json:"constraintNdcgImprovement"`
	ConstraintPass             bool    `json:"constraintPass"`
	PinyinTop10Improvement     float64 `json:"pinyinTop10Improvement"`
	PinyinZeroResultDrop       float64 `json:"pinyinZeroResultDrop"`
	PinyinPass                 bool    `json:"pinyinPass"`
	OverallNDCGImprovement     float64 `json:"overallNdcgImprovement"`
	OverallRecallNoDecrease    bool    `json:"overallRecallNoDecrease"`
	OverallPass                bool    `json:"overallPass"`
	GarbagePass                bool    `json:"garbagePass"`
	DiversityEvaluated         bool    `json:"diversityEvaluated"`
	DiversityPass              bool    `json:"diversityPass"`
	AllPass                    bool    `json:"allPass"`
}

type Phase2EvalOptions struct {
	Now          time.Time
	Dict         *Dictionary
	Reranker     Reranker
	CalculateANN bool
}

type Phase2EvalReport struct {
	Version                  string                           `json:"version"`
	Split                    string                           `json:"split"`
	Params                   map[string]any                   `json:"params"`
	EmbeddingClient          string                           `json:"embeddingClient,omitempty"`
	EmbeddingEndpoint        string                           `json:"embeddingEndpoint,omitempty"`
	Baseline                 map[string]Phase2CategoryMetrics `json:"baseline"`
	Phase1                   map[string]Phase2CategoryMetrics `json:"phase1"`
	Phase2                   map[string]Phase2CategoryMetrics `json:"phase2"`
	BaselineOverall          Phase2CategoryMetrics            `json:"baselineOverall"`
	Phase1Overall            Phase2CategoryMetrics            `json:"phase1Overall"`
	Phase2Overall            Phase2CategoryMetrics            `json:"phase2Overall"`
	RouteCounts              map[string]int                   `json:"routeCounts"`
	SuggestionRate           float64                          `json:"suggestionRate"`
	AvgExpansions            float64                          `json:"avgExpansions"`
	RerankUsed               int                              `json:"rerankUsed"`
	RerankSkipped            int                              `json:"rerankSkipped"`
	RerankStatus             map[string]int                   `json:"rerankStatus"`
	Acceptance               Phase2Acceptance                 `json:"acceptance"`
	ANNRecallAt50            float64                          `json:"annRecallAt50,omitempty"`
	ANNRecallAt50Source      string                           `json:"annRecallAt50Source,omitempty"`
	ANNRecallAt50Large       float64                          `json:"annRecallAt50Large,omitempty"`
	ANNRecallAt50LargeSource string                           `json:"annRecallAt50LargeSource,omitempty"`
}

type phase2EvalIndex struct {
	normTitle      map[string]string
	normBody       map[string]string
	normTags       map[string][]string
	pinyinFull     map[string]string
	pinyinInitials map[string]string
	byID           map[string]EvalDocument
}

func buildPhase2EvalIndex(docs []EvalDocument) *phase2EvalIndex {
	idx := &phase2EvalIndex{
		normTitle: make(map[string]string, len(docs)), normBody: make(map[string]string, len(docs)),
		normTags: make(map[string][]string, len(docs)), pinyinFull: make(map[string]string, len(docs)),
		pinyinInitials: make(map[string]string, len(docs)), byID: make(map[string]EvalDocument, len(docs)),
	}
	for _, d := range docs {
		idx.byID[d.PostID] = d
		idx.normTitle[d.PostID] = normalizePhase2(d.Title)
		idx.normBody[d.PostID] = normalizePhase2(d.Body)
		tags := make([]string, 0, len(d.Tags))
		for _, t := range d.Tags {
			tags = append(tags, normalizePhase2(t))
		}
		idx.normTags[d.PostID] = tags
		// Mirror production post_search_alias_documents projection:
		// title/body/tags fields concatenated with spaces, separately for full
		// pinyin and initials. Both fields are searched by supplemental recall.
		tagsText := strings.Join(d.Tags, " ")
		idx.pinyinFull[d.PostID] = strings.Join([]string{
			PinyinFull(d.Title), PinyinFull(d.Body), PinyinFull(tagsText),
		}, " ")
		idx.pinyinInitials[d.PostID] = strings.Join([]string{
			PinyinInitials(d.Title), PinyinInitials(d.Body), PinyinInitials(tagsText),
		}, " ")
	}
	return idx
}

func phase2MainLiteralCandidates(docs []EvalDocument, idx *phase2EvalIndex, analysis QueryAnalysis, cfg Config) ([]LiteralCandidate, map[string]bool) {
	e := cfg.Effective()
	needle := strings.ToLower(strings.TrimSpace(analysis.LiteralKeyword))
	if needle == "" {
		return nil, map[string]bool{}
	}
	type scored struct {
		cand      LiteralCandidate
		relevance float64
	}
	out := make([]scored, 0, 32)
	seen := map[string]bool{}
	for _, d := range docs {
		title := strings.ToLower(strings.TrimSpace(d.Title))
		body := strings.ToLower(strings.TrimSpace(d.Body))
		tagMatch := false
		tagExact := false
		for _, tag := range d.Tags {
			nt := strings.ToLower(strings.TrimSpace(tag))
			if strings.Contains(nt, needle) {
				tagMatch = true
			}
			if nt == needle {
				tagExact = true
			}
		}
		titleMatch := strings.Contains(title, needle)
		titleExact := title == needle
		bodyMatch := strings.Contains(body, needle)
		if !titleMatch && !bodyMatch && !tagMatch {
			continue
		}
		relevance := e.BodyTagWeight
		if titleExact {
			relevance = e.TitleExactWeight
		} else if titleMatch {
			relevance = e.TitleContainsWeight
		}
		exact := titleExact || tagExact
		if !exact && bodyMatch && identifierKeyword(needle) {
			exact = true
		}
		out = append(out, scored{
			cand: LiteralCandidate{
				PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt.UTC(), Ordinal: d.Ordinal,
				Relevance: relevance, Exact: exact, MatchedTitle: titleMatch, MatchedTags: tagMatch, MatchedBody: bodyMatch,
				Title: d.Title, Body: d.Body, Tags: d.Tags, AuthorID: d.AuthorID,
			},
			relevance: relevance,
		})
		seen[d.PostID] = true
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].relevance != out[j].relevance {
			return out[i].relevance > out[j].relevance
		}
		a, b := out[i].cand, out[j].cand
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal > b.Ordinal
		}
		return a.PostID > b.PostID
	})
	limit := e.CandidatePool
	if len(out) > limit {
		out = out[:limit]
	}
	result := make([]LiteralCandidate, len(out))
	for i := range out {
		result[i] = out[i].cand
	}
	return result, seen
}

func phase2SupplementCandidates(docs []EvalDocument, idx *phase2EvalIndex, analysis QueryAnalysis, cfg Config, mainSeen map[string]bool) []LiteralCandidate {
	e := cfg.Effective()
	if analysis.Route == RouteIdentifier || analysis.Route == RouteGarbage || (len(analysis.RecallTerms) == 0 && len(analysis.PinyinTokens) == 0) {
		return nil
	}
	type termWeight struct {
		term   string
		weight float64
		source string
	}
	terms := make([]termWeight, 0, len(analysis.RecallTerms))
	for _, ex := range analysis.RecallTerms {
		terms = append(terms, termWeight{term: normalizePhase2(ex.Term), weight: ex.Weight, source: ex.Source})
	}
	multiContent := MultiContentFullDictionaryQuery(analysis)
	var contentGroups []ContentRecallGroup
	if multiContent {
		contentGroups = ContentRecallGroups(analysis)
	}
	type scored struct {
		cand       LiteralCandidate
		matchScore float64
		matched    int
		titleScore float64
	}
	out := make([]scored, 0, 32)
	for _, d := range docs {
		if mainSeen[d.PostID] {
			continue
		}
		nt, nb, ntgs, py, pyInit := idx.normTitle[d.PostID], idx.normBody[d.PostID], idx.normTags[d.PostID], idx.pinyinFull[d.PostID], idx.pinyinInitials[d.PostID]
		titleHit, bodyHit, tagHit := false, false, false
		matchScore := 0.0
		matched := 0
		titleScore := 0.0
		bestWeight := 0.0
		bestSource := ""
		var matchedTerms map[string]bool
		if multiContent {
			matchedTerms = make(map[string]bool, len(contentGroups)*2)
		}
		for _, tw := range terms {
			if tw.term == "" {
				continue
			}
			termMatch := false
			if strings.Contains(nt, tw.term) {
				titleHit = true
				termMatch = true
				matchScore += tw.weight * 1.5
				titleScore += tw.weight
			}
			if tagsContain(ntgs, tw.term) {
				tagHit = true
				if !strings.Contains(nt, tw.term) {
					matchScore += tw.weight * 1.1
				}
				termMatch = true
			}
			if strings.Contains(nb, tw.term) {
				bodyHit = true
				if !strings.Contains(nt, tw.term) && !tagsContain(ntgs, tw.term) {
					matchScore += tw.weight * 0.8
				}
				termMatch = true
			}
			if termMatch {
				matched++
				if multiContent {
					matchedTerms[tw.term] = true
				}
				if tw.weight > bestWeight {
					bestWeight = tw.weight
					bestSource = tw.source
				}
			}
		}
		// Pinyin index: every non-trivial token must be present in the
		// document's pinyin field.
		if len(analysis.PinyinTokens) > 0 {
			tokens := make([]string, 0, len(analysis.PinyinTokens))
			for _, tok := range analysis.PinyinTokens {
				if len(tok) >= 2 {
					tokens = append(tokens, tok)
				}
			}
			if len(tokens) > 0 {
				all := true
				for _, tok := range tokens {
					if !strings.Contains(py, tok) && !strings.Contains(pyInit, tok) {
						all = false
						break
					}
				}
				if all {
					bodyHit = true
					matched += len(tokens)
					matchScore += float64(len(tokens)) * e.TypoWeight
					if bestWeight < e.TypoWeight {
						bestWeight = e.TypoWeight
						bestSource = "pinyin"
					}
					titleText := d.Title + " " + strings.Join(d.Tags, " ")
					titleAll := true
					for _, tok := range tokens {
						if !strings.Contains(PinyinFull(titleText), tok) && !strings.Contains(PinyinInitials(titleText), tok) {
							titleAll = false
							break
						}
					}
					if titleAll {
						titleHit = true
						titleScore += e.TypoWeight
					}
				}
			}
		}
		if !titleHit && !bodyHit && !tagHit {
			continue
		}
		// Multi-content full-dictionary queries require every non-intent
		// content match group to be covered by at least one of its recall
		// terms; a strong total hit count from aliases of a single group is
		// not sufficient and would dilute dense semantic/grouping results.
		if multiContent && !ContentRecallGroupsCovered(contentGroups, func(term string) bool { return matchedTerms[term] }) {
			continue
		}
		if matchScore <= 0 {
			matchScore = e.ExpansionWeight
		}
		weight := e.ExpansionWeight + 0.12*float64(maxIntLocal(matched-1, 0))
		if weight > 0.95 {
			weight = 0.95
		}
		out = append(out, scored{
			cand: LiteralCandidate{
				PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt.UTC(), Ordinal: d.Ordinal,
				Relevance: 1, MatchedTitle: titleHit, MatchedTags: tagHit, MatchedBody: bodyHit,
				Title: d.Title, Body: d.Body, Tags: d.Tags, AuthorID: d.AuthorID,
				Supplement: true, ExpansionSource: bestSource, ExpansionWeight: weight,
			},
			matchScore: matchScore, matched: matched, titleScore: titleScore,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].matchScore != out[j].matchScore {
			return out[i].matchScore > out[j].matchScore
		}
		if out[i].matched != out[j].matched {
			return out[i].matched > out[j].matched
		}
		a, b := out[i].cand, out[j].cand
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal > b.Ordinal
		}
		return a.PostID > b.PostID
	})
	if len(out) > e.CandidatePool {
		out = out[:e.CandidatePool]
	}
	res := make([]LiteralCandidate, len(out))
	for i := range out {
		res[i] = out[i].cand
	}
	return res
}

// FilterPhase2SupplementCandidates keeps supplemental recall from diluting an
// already healthy semantic route: candidates already present in semantic keep
// their pure semantic score, and new expansion-only candidates are added only
// when the semantic route is sparse or the query explicitly relies on
// pinyin/typo recall. Supplemental aliases remain active for sparse routes.
func FilterPhase2SupplementCandidates(supp []LiteralCandidate, semantic []SemanticCandidate, analysis QueryAnalysis) []LiteralCandidate {
	if len(supp) == 0 {
		return supp
	}
	semIDs := make(map[string]bool, len(semantic))
	for _, sc := range semantic {
		semIDs[sc.PostID] = true
	}
	typoOrPinyin := len(analysis.PinyinTokens) > 0 || len(analysis.SuggestedTerms) > 0 || len(analysis.PinyinMatches) > 0
	// A query fully covered by dictionary matches (for example 高等数学,
	// 求购台灯 or 高数 教材) keeps bidirectional alias/content recall active
	// even when semantic is dense. Multi-content queries additionally require
	// every non-intent content match group to be covered by each candidate
	// (enforced during generation, SQL filtering and the final C Gate), so a
	// single-group weak expansion cannot dilute dense semantic/grouping results.
	fullDictionaryQuery := dictionaryMatchesCoverQuery(analysis)
	keepNew := typoOrPinyin || fullDictionaryQuery || len(semantic) < 3
	multiContent := MultiContentFullDictionaryQuery(analysis)
	var contentGroups []ContentRecallGroup
	if multiContent {
		contentGroups = ContentRecallGroups(analysis)
	}
	filtered := make([]LiteralCandidate, 0, len(supp))
	for _, sc := range supp {
		if semIDs[sc.PostID] {
			continue
		}
		if !keepNew {
			continue
		}
		// If the candidate carries visible content, re-check group coverage in
		// the same way generation did. SQL-only candidates keep the validated
		// SQL/projection gate (their content fields are not loaded here).
		if multiContent && (sc.Title != "" || sc.Body != "" || len(sc.Tags) > 0) {
			content := normalizePhase2(sc.Title) + " " + normalizePhase2(sc.Body)
			for _, tag := range sc.Tags {
				content += " " + normalizePhase2(tag)
			}
			if !ContentRecallGroupsCovered(contentGroups, func(term string) bool { return strings.Contains(content, term) }) {
				continue
			}
		}
		filtered = append(filtered, sc)
	}
	return filtered
}

// MultiContentFullDictionaryQuery reports a query fully covered by dictionary
// matches with two or more non-intent content groups (e.g. 高数 教材). Such
// queries keep full-dictionary alias recall but require supplement candidates
// to cover every content group.
func MultiContentFullDictionaryQuery(analysis QueryAnalysis) bool {
	return dictionaryMatchesCoverQuery(analysis) && len(ContentRecallGroups(analysis)) > 1
}

func nonIntentDictionaryMatchCount(analysis QueryAnalysis) int {
	count := 0
	for _, m := range analysis.DictionaryMatches {
		if m.Entry.Category != "意图" {
			count++
		}
	}
	return count
}

func dictionaryMatchesCoverQuery(analysis QueryAnalysis) bool {
	runes := []rune(analysis.Normalized)
	if len(runes) == 0 || len(analysis.DictionaryMatches) == 0 {
		return false
	}
	covered := make([]bool, len(runes))
	nonIntent := 0
	for _, m := range analysis.DictionaryMatches {
		if m.Entry.Category != "意图" {
			nonIntent++
		}
		for i := m.Start; i < m.End && i < len(covered); i++ {
			if i >= 0 {
				covered[i] = true
			}
		}
	}
	if nonIntent == 0 {
		return false
	}
	for i, r := range runes {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		if !covered[i] {
			return false
		}
	}
	return true
}

func maxIntLocal(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func phase2SemanticCandidates(ctx context.Context, docs []EvalDocument, cache *EvalEmbeddingCache, keyword string, maxDist float64, cfg Config) ([]SemanticCandidate, error) {
	e := cfg.Effective()
	qvec, err := cache.queryVector(ctx, NormalizeQuery(keyword))
	if err != nil {
		return nil, err
	}
	semantic := make([]SemanticCandidate, 0, 32)
	for _, d := range docs {
		dv, err := cache.documentVector(ctx, d)
		if err != nil {
			return nil, err
		}
		dist, err := CosineDistance(qvec, dv)
		if err != nil {
			return nil, err
		}
		if dist <= maxDist {
			semantic = append(semantic, SemanticCandidate{
				PostID: d.PostID, ChannelID: d.ChannelID, PublishedAt: d.PublishedAt, Ordinal: d.Ordinal,
				Distance: dist, Title: d.Title, Body: d.Body, Tags: d.Tags, AuthorID: d.AuthorID,
			})
		}
	}
	sortPhase2Semantic(semantic)
	if len(semantic) > e.SemanticTopK {
		semantic = semantic[:e.SemanticTopK]
	}
	return semantic, nil
}

// Phase2Offline mirrors production phase-two ranking: query analysis, literal
// main candidates, bounded supplemental dictionary/pinyin recall, route-based
// semantic threshold/skip, RRF fusion, local rerank with score blending, then
// diversity/status/freshness adjustments and channel grouping.
type Phase2OfflineResult struct {
	IDs          []string
	Analysis     QueryAnalysis
	LexCount     int
	SemCount     int
	FusedCount   int
	RerankUsed   bool
	RerankStatus string
	Expansions   int
	GroupOrder   []string
}

func Phase2Offline(ctx context.Context, docs []EvalDocument, idx *phase2EvalIndex, keyword, channelID string, cache *EvalEmbeddingCache, cfg Config, dict *Dictionary, reranker Reranker, now time.Time) (Phase2OfflineResult, error) {
	e := cfg.Effective()
	res := Phase2OfflineResult{}
	if idx == nil {
		idx = buildPhase2EvalIndex(docs)
	}
	if dict == nil {
		dict = DefaultDictionary()
	}
	analysis := AnalyzeQuery(keyword, dict, e, now)
	res.Analysis = analysis
	res.Expansions = len(analysis.Expansions)
	if channelID != "" {
		docs = filterEvalDocsByChannel(docs, channelID)
	}
	literal, mainSeen := phase2MainLiteralCandidates(docs, idx, analysis, e)
	supplement := phase2SupplementCandidates(docs, idx, analysis, e, mainSeen)
	res.LexCount = len(literal) + len(supplement)
	var semantic []SemanticCandidate
	if analysis.SemanticEnabled {
		sem, err := phase2SemanticCandidates(ctx, docs, cache, keyword, analysis.SemanticMaxDist, e)
		if err != nil {
			return res, err
		}
		semantic = sem
	}
	res.SemCount = len(semantic)
	supplement = FilterPhase2SupplementCandidates(supplement, semantic, analysis)
	literal = append(literal, supplement...)
	res.LexCount = len(literal)
	fused := Fuse(literal, semantic, FusionConfigFrom(e))
	res.FusedCount = len(fused)
	if len(fused) == 0 {
		return res, nil
	}
	if analysis.RerankAllowed && e.RerankEnabled {
		topN := e.RerankTopN
		if topN > len(fused) {
			topN = len(fused)
		}
		if reranker == nil {
			reranker = NewLocalReranker(e.RerankModel)
		}
		req := RerankRequest{Query: analysis, Model: reranker.Name()}
		req.Candidates = make([]RerankCandidate, 0, topN)
		for _, c := range fused[:topN] {
			req.Candidates = append(req.Candidates, RerankCandidate{
				PostID: c.PostID, Title: c.Title, Tags: c.Tags, Body: c.Body,
				ChannelID: c.ChannelID, PublishedAt: c.PublishedAt, Exact: c.Exact,
			})
		}
		rr, err := reranker.Rerank(ctx, req)
		if err != nil || len(rr) != topN {
			res.RerankStatus = RerankStatusError
		} else {
			raw := make(map[string]float64, topN)
			for _, r := range rr {
				if r.Index < 0 || r.Index >= topN || math.IsNaN(r.Score) || math.IsInf(r.Score, 0) {
					res.RerankStatus = RerankStatusInvalid
					raw = nil
					break
				}
				raw[req.Candidates[r.Index].PostID] = r.Score
			}
			if raw != nil && len(raw) == topN {
				ApplyRerank(fused, normalizeRerankScores(raw), e.RerankScoreScale)
				res.RerankUsed = true
				res.RerankStatus = RerankStatusOK
			} else if res.RerankStatus == "" {
				res.RerankStatus = RerankStatusInvalid
			}
		}
	} else {
		res.RerankStatus = RerankStatusSkipped
	}
	if e.Phase2RankingActive() {
		fused, _ = AdjustRanking(fused, analysis, e, now)
	}
	groupOrder := BuildGroupOrder(fused, channelID)
	ordered := OrderByGroups(fused, groupOrder)
	res.GroupOrder = groupOrder
	res.IDs = make([]string, len(ordered))
	for i, c := range ordered {
		res.IDs[i] = c.PostID
	}
	return res, nil
}

func sortPhase2Semantic(c []SemanticCandidate) {
	sort.SliceStable(c, func(i, j int) bool {
		a, b := c[i], c[j]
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
}

func filterEvalDocsByChannel(docs []EvalDocument, channelID string) []EvalDocument {
	out := make([]EvalDocument, 0, len(docs))
	for _, d := range docs {
		if d.ChannelID == channelID {
			out = append(out, d)
		}
	}
	return out
}

type phase2Accum struct {
	n, ndcg10, ndcg20, recall50, mrr10, zero, hit10                         float64
	exactN, nonDegraded                                                     float64
	garbageN, garbageBad, garbageIrrelevant                                 float64
	divN, templateShareSum, authorShareSum, templateMax, authorMax, coreHit float64
}

func (a *phase2Accum) add(ids []string, q EvalQuery, qrels map[string]int, refIDs []string, docsByID map[string]EvalDocument) {
	a.n++
	nd10 := NDCGAtK(ids, qrels, 10)
	a.ndcg10 += nd10
	a.ndcg20 += NDCGAtK(ids, qrels, 20)
	a.recall50 += RecallAtK(ids, qrels, 50)
	a.mrr10 += MRRAtK(ids, qrels, 10)
	if len(ids) == 0 {
		a.zero++
	}
	hit := false
	for i, id := range ids {
		if i >= 10 {
			break
		}
		if qrels[id] >= 2 {
			hit = true
			break
		}
	}
	if hit {
		a.hit10++
	}
	if q.Category == "exact" || q.Category == "identifier" {
		a.exactN++
		ref := NDCGAtK(refIDs, qrels, 10)
		if nd10 >= ref-1e-9 {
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
		a.garbageIrrelevant += float64(irrelevant)
		if irrelevant >= 3 {
			a.garbageBad++
		}
	}
	if q.Category == "diversity" {
		a.divN++
		tShare, aShare := concentrationFromIDs(ids, docsByID, 10)
		a.templateShareSum += tShare
		a.authorShareSum += aShare
		if tShare > a.templateMax {
			a.templateMax = tShare
		}
		if aShare > a.authorMax {
			a.authorMax = aShare
		}
		for i, id := range ids {
			if i >= 10 {
				break
			}
			if qrels[id] == 3 {
				a.coreHit++
				break
			}
		}
	}
}

func (a *phase2Accum) metrics() Phase2CategoryMetrics {
	if a.n == 0 {
		return Phase2CategoryMetrics{}
	}
	m := Phase2CategoryMetrics{
		Queries: int(a.n), NDCGAt10: a.ndcg10 / a.n, NDCGAt20: a.ndcg20 / a.n,
		RecallAt50: a.recall50 / a.n, MRRAt10: a.mrr10 / a.n, ZeroResultRate: a.zero / a.n,
		Top10HitRate: a.hit10 / a.n,
	}
	if a.exactN > 0 {
		m.ExactNonDegraded = a.nonDegraded / a.exactN
	}
	if a.garbageN > 0 {
		m.GarbageBadRate = a.garbageBad / a.garbageN
		m.GarbageIrrelevantMean = a.garbageIrrelevant / a.garbageN
	}
	if a.divN > 0 {
		m.TemplateShareMean = a.templateShareSum / a.divN
		m.AuthorShareMean = a.authorShareSum / a.divN
		m.TemplateShareMax = a.templateMax
		m.AuthorShareMax = a.authorMax
		m.CoreTargetHitRate = a.coreHit / a.divN
	}
	return m
}

func concentrationFromIDs(ids []string, docsByID map[string]EvalDocument, limit int) (float64, float64) {
	if limit > len(ids) {
		limit = len(ids)
	}
	if limit == 0 {
		return 0, 0
	}
	tCount := map[string]int{}
	aCount := map[string]int{}
	for _, id := range ids[:limit] {
		d, ok := docsByID[id]
		if !ok {
			continue
		}
		if key := TemplateKey(d.Title, d.Body); key != "" && key != "\x1f" {
			tCount[key]++
		}
		if d.AuthorID != "" {
			aCount[d.AuthorID]++
		}
	}
	maxT, maxA := 0, 0
	for _, n := range tCount {
		if n > maxT {
			maxT = n
		}
	}
	for _, n := range aCount {
		if n > maxA {
			maxA = n
		}
	}
	return float64(maxT) / float64(limit), float64(maxA) / float64(limit)
}

// RunPhase2Eval evaluates baseline (literal), phase-one hybrid and phase-two
// ranking over a fixed asset split. Calibration is for tuning; holdout is for
// acceptance. It never modifies the assets.
func RunPhase2Eval(ctx context.Context, assets EvalAssets, cache *EvalEmbeddingCache, cfg Config, split string, opts Phase2EvalOptions) (Phase2EvalReport, error) {
	e := cfg.Effective()
	if opts.Now.IsZero() {
		opts.Now = fixedPhase2EvalTime
	}
	dict := opts.Dict
	if dict == nil {
		dict = DefaultDictionary()
	}
	// Phase-one hybrid uses the calibrated phase-one parameters with phase-two
	// ranking features disabled so the comparison is a true phase-one baseline.
	phase1Cfg := e
	phase1Cfg.UnderstandingEnabled = false
	phase1Cfg.DictionaryEnabled = false
	phase1Cfg.RerankEnabled = false
	phase1Cfg.DiversityEnabled = false
	phase1Cfg.FreshnessEnabled = false
	phase1Cfg.DictionaryVersion = DefaultDictionaryVersion
	phase1Cfg = phase1Cfg.Effective()

	report := Phase2EvalReport{
		Version: assets.Manifest.Version, Split: split,
		Params: map[string]any{
			"embeddingModel": e.EmbeddingModel, "embeddingDimension": e.EmbeddingDimension,
			"maxCosineDistance": e.MaxCosineDistance, "rrfK": e.RRFK,
			"lexicalWeight": e.LexicalWeight, "semanticWeight": e.SemanticWeight,
			"exactMatchBoost": e.ExactMatchBoost, "candidatePool": e.CandidatePool,
			"semanticTopK": e.SemanticTopK, "understandingEnabled": e.UnderstandingEnabled,
			"dictionaryEnabled": e.DictionaryEnabled, "dictionaryVersion": dict.DictDigestForVersion(),
			"rerankEnabled": e.RerankEnabled, "rerankClient": e.RerankClient, "rerankModel": e.RerankModel,
			"rerankTimeoutMs": e.RerankTimeoutMS, "rerankTopN": e.RerankTopN, "rerankScoreScale": e.RerankScoreScale,
			"diversityEnabled": e.DiversityEnabled, "diversityTemplateCap": e.DiversityTemplateCap, "diversityAuthorCap": e.DiversityAuthorCap, "templatePenalty": e.TemplatePenalty, "authorPenalty": e.AuthorPenalty,
			"closedStatusPenalty": e.ClosedStatusPenalty, "freshnessEnabled": e.FreshnessEnabled,
			"freshnessHalfLifeHours": e.FreshnessHalfLifeHrs, "freshnessBucketSeconds": e.FreshnessBucketSecs,
			"shortRouteDistanceFactor": e.ShortRouteDistanceFactor, "expansionWeight": e.ExpansionWeight,
			"typoWeight": e.TypoWeight, "maxExpansions": e.MaxExpansions,
			"evalNow": opts.Now.UTC().Format(time.RFC3339),
		},
		Baseline: make(map[string]Phase2CategoryMetrics), Phase1: make(map[string]Phase2CategoryMetrics),
		Phase2: make(map[string]Phase2CategoryMetrics), RouteCounts: map[string]int{},
		RerankStatus: map[string]int{}, Acceptance: Phase2Acceptance{},
	}
	qrelsByQuery := make(map[string]map[string]int)
	for _, j := range assets.Qrels {
		if qrelsByQuery[j.QueryID] == nil {
			qrelsByQuery[j.QueryID] = map[string]int{}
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
	idx := buildPhase2EvalIndex(assets.Corpus)
	baseAcc := map[string]*phase2Accum{}
	p1Acc := map[string]*phase2Accum{}
	p2Acc := map[string]*phase2Accum{}
	get := func(m map[string]*phase2Accum, k string) *phase2Accum {
		if m[k] == nil {
			m[k] = &phase2Accum{}
		}
		return m[k]
	}
	suggestionCount, expansionSum, queryCount := 0, 0, 0
	for _, q := range assets.Queries {
		if split != "" && q.Split != split {
			continue
		}
		qrels := qrelsByQuery[q.ID]
		queryCount++
		// Baseline: literal online model.
		baseIDs := LiteralBaseline(assets.Corpus, q.Text, "", "relevance")
		// Phase-one hybrid (production phase-one offline model).
		p1Res, err := HybridOffline(ctx, assets.Corpus, q.Text, "", cache, phase1Cfg)
		if err != nil {
			return report, err
		}
		p1IDs := p1Res.IDs
		// Phase-two model.
		p2Res, err := Phase2Offline(ctx, assets.Corpus, idx, q.Text, "", cache, e, dict, opts.Reranker, opts.Now)
		if err != nil {
			return report, err
		}
		report.RouteCounts[p2Res.Analysis.Route]++
		report.RerankStatus[p2Res.RerankStatus]++
		if p2Res.Analysis.Suggestion != "" {
			suggestionCount++
		}
		expansionSum += p2Res.Expansions
		if p2Res.RerankUsed {
			report.RerankUsed++
		} else {
			report.RerankSkipped++
		}
		baseAcc[q.Category] = get(baseAcc, q.Category)
		baseAcc["overall"] = get(baseAcc, "overall")
		baseAcc[q.Category].add(baseIDs, q, qrels, baseIDs, idx.byID)
		baseAcc["overall"].add(baseIDs, q, qrels, baseIDs, idx.byID)
		p1Acc[q.Category] = get(p1Acc, q.Category)
		p1Acc["overall"] = get(p1Acc, "overall")
		p1Acc[q.Category].add(p1IDs, q, qrels, baseIDs, idx.byID)
		p1Acc["overall"].add(p1IDs, q, qrels, baseIDs, idx.byID)
		p2Acc[q.Category] = get(p2Acc, q.Category)
		p2Acc["overall"] = get(p2Acc, "overall")
		p2Acc[q.Category].add(p2Res.IDs, q, qrels, p1IDs, idx.byID)
		p2Acc["overall"].add(p2Res.IDs, q, qrels, p1IDs, idx.byID)
	}
	convert := func(m map[string]*phase2Accum) map[string]Phase2CategoryMetrics {
		out := make(map[string]Phase2CategoryMetrics, len(m))
		for k, a := range m {
			out[k] = a.metrics()
		}
		return out
	}
	report.Baseline = convert(baseAcc)
	report.Phase1 = convert(p1Acc)
	report.Phase2 = convert(p2Acc)
	report.BaselineOverall = report.Baseline["overall"]
	report.Phase1Overall = report.Phase1["overall"]
	report.Phase2Overall = report.Phase2["overall"]
	if queryCount > 0 {
		report.SuggestionRate = float64(suggestionCount) / float64(queryCount)
		report.AvgExpansions = float64(expansionSum) / float64(queryCount)
	}
	report.Acceptance = evaluatePhase2Acceptance(report)
	if opts.CalculateANN {
		ann, err := EvaluateANNRecallWithCache(ctx, assets, cache, phase1Cfg)
		if err != nil {
			return report, err
		}
		report.ANNRecallAt50 = ann
		report.ANNRecallAt50Source = "local-model"
	}
	return report, nil
}

func evaluatePhase2Acceptance(r Phase2EvalReport) Phase2Acceptance {
	var a Phase2Acceptance
	exact := r.Phase2["exact"]
	ident := r.Phase2["identifier"]
	if exact.Queries == 0 && ident.Queries == 0 {
		a.ExactIdentifierNonDegraded = true
	} else {
		ok := true
		if exact.Queries > 0 && exact.ExactNonDegraded < 1-1e-9 {
			ok = false
		}
		if ident.Queries > 0 && ident.ExactNonDegraded < 1-1e-9 {
			ok = false
		}
		a.ExactIdentifierNonDegraded = ok
	}
	relImprove := func(p2, p1 float64) float64 {
		if p1 <= 1e-12 {
			if p2 > 1e-12 {
				return 1.0
			}
			return 0
		}
		return (p2 - p1) / p1
	}
	negP2, negP1 := r.Phase2["negation_attribute"], r.Phase1["negation_attribute"]
	a.ConstraintNDCGImprovement = relImprove(negP2.NDCGAt10, negP1.NDCGAt10)
	a.ConstraintPass = negP2.Queries == 0 || negP2.NDCGAt10 >= negP1.NDCGAt10*1.15-1e-9 || (negP1.NDCGAt10 <= 1e-12 && negP2.NDCGAt10 > 1e-12)
	typoP2, typoP1 := r.Phase2["typo_pinyin"], r.Phase1["typo_pinyin"]
	a.PinyinTop10Improvement = relImprove(typoP2.Top10HitRate, typoP1.Top10HitRate)
	a.PinyinZeroResultDrop = typoP1.ZeroResultRate - typoP2.ZeroResultRate
	a.PinyinPass = typoP2.Queries == 0 || a.PinyinTop10Improvement >= 0.5-1e-9 ||
		(typoP1.Top10HitRate <= 1e-12 && typoP2.Top10HitRate >= 0.5) || a.PinyinZeroResultDrop >= 0.2
	a.OverallNDCGImprovement = relImprove(r.Phase2Overall.NDCGAt10, r.Phase1Overall.NDCGAt10)
	a.OverallRecallNoDecrease = r.Phase2Overall.RecallAt50 >= r.Phase1Overall.RecallAt50-1e-9
	a.OverallPass = r.Phase2Overall.NDCGAt10 >= r.Phase1Overall.NDCGAt10*1.15-1e-9 && a.OverallRecallNoDecrease
	garbP2, garbP1 := r.Phase2["garbage"], r.Phase1["garbage"]
	a.GarbagePass = garbP2.Queries == 0 || (garbP2.GarbageBadRate <= garbP1.GarbageBadRate+1e-9 && garbP2.GarbageIrrelevantMean <= garbP1.GarbageIrrelevantMean+1e-9)
	div := r.Phase2["diversity"]
	if div.Queries > 0 {
		a.DiversityEvaluated = true
		a.DiversityPass = div.TemplateShareMax <= 0.5+1e-9 && div.AuthorShareMax <= 0.5+1e-9 && div.CoreTargetHitRate >= 1-1e-9
	}
	a.AllPass = a.ExactIdentifierNonDegraded && a.ConstraintPass && a.PinyinPass && a.OverallPass && a.GarbagePass && (!a.DiversityEvaluated || a.DiversityPass)
	return a
}

var _ = fmt.Sprintf
var _ = sort.Strings
