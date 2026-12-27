package searchrelevance

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Query route values. Routes are observable in logs/debug views and select
// retrieval behavior; they never replace the authoritative literal match.
const (
	RouteIdentifier  = "identifier"
	RoutePhrase      = "phrase"
	RouteLongNatural = "long_natural"
	RouteShortBroad  = "short_broad"
	RouteGarbage     = "garbage"
	RouteStandard    = "standard"
)

const (
	IntentBuy        = "buy"
	IntentSell       = "sell"
	IntentCarpool    = "carpool"
	IntentLostFound  = "lost_found"
	IntentTeam       = "team"
	IntentHelp       = "help"
	IntentDiscussion = "discussion"
	IntentOther      = "other"
)

// StructuredExtraction holds typed constraints extracted from a query. The
// flat Extractions list is the canonical form used by evaluation (F1) and
// rerank features; typed fields are derived from the same rules.
type StructuredExtraction struct {
	PriceMin    *float64
	PriceMax    *float64
	Grades      []string
	Semesters   []string
	Conditions  []string
	Statuses    []string
	Times       []string
	Buildings   []string
	CourseCodes []string
	Identifiers []string
	Tags        []string
}

// Negation is one detected exclusion term (for example 不要二手 -> 二手).
type Negation struct {
	Term       string `json:"term"`
	Normalized string `json:"normalized"`
	Pattern    string `json:"pattern"`
	Start      int    `json:"start"`
	End        int    `json:"end"`
}

// Expansion is one bounded supplemental recall term derived from the campus
// dictionary, pinyin resolution or typo suggestion.
type Expansion struct {
	Term   string  `json:"term"`
	Weight float64 `json:"weight"`
	Source string  `json:"source"` // dictionary|pinyin|typo
}

// QueryAnalysis is the deterministic phase-two interpretation of one query.
// It contains no persistent raw query copies beyond normal processing.
type QueryAnalysis struct {
	Original       string
	Normalized     string
	LiteralKeyword string // inner quoted phrase when present, otherwise original

	Structured StructuredExtraction
	Negations  []Negation
	Intent     string

	Route       string
	RouteReason string

	DictionaryVersion string
	DictionaryDigest  string
	DictionaryMatches []Match
	Expansions        []Expansion
	RecallTerms       []Expansion

	PinyinTokens    []string
	PinyinMatches   []PinyinMatch
	SuggestedTerms  []string
	Suggestion      string
	LiteralFallback bool

	SemanticEnabled bool
	RerankAllowed   bool
	SemanticMaxDist float64
	RerankThreshold bool
	KnownCoverage   float64
	QuotedPhrase    string
	AnalyzedAt      string
}

// IsFailureFallback reports whether extraction was skipped and the query
// falls back to the original literal text.
func (a QueryAnalysis) IsFailureFallback() bool { return a.LiteralFallback }

// SuggestionText returns the user-facing "did you mean" text, if any.
func (a QueryAnalysis) SuggestionText() string {
	if a.Suggestion == "" {
		return ""
	}
	return "你是不是想找 " + a.Suggestion
}

var (
	rePriceNumber      = `(?:\d+(?:\.\d+)?|[零一二两三四五六七八九十百千万]+)`
	rePriceRange       = regexp.MustCompile(`(` + rePriceNumber + `)\s*(?:元|块|rmb|¥|￥)?\s*(?:-|~|—|到|至)\s*(` + rePriceNumber + `)\s*(元|块|rmb|¥|￥)?`)
	rePriceMaxSuffix   = regexp.MustCompile(`(` + rePriceNumber + `)\s*(?:元|块|rmb|¥|￥)?\s*(?:以内|以下|之内|封顶)`)
	rePriceMaxPrefix   = regexp.MustCompile(`(?:预算|最多|不超过|低于|小于|不高于|价格不超过|控制在|价格|售价|价位在?)\s*(?:在)?\s*(` + rePriceNumber + `)\s*(元|块|rmb|¥|￥)?`)
	rePriceMinSuffix   = regexp.MustCompile(`(` + rePriceNumber + `)\s*(?:元|块|rmb|¥|￥)?\s*(?:以上|起)`)
	rePriceMinPrefix   = regexp.MustCompile(`(?:至少|不低于|高于|大于|最低)\s*(` + rePriceNumber + `)\s*(元|块|rmb|¥|￥)?`)
	rePriceSingle      = regexp.MustCompile(`(` + rePriceNumber + `)\s*(?:元|块|rmb|¥|￥)`)
	rePriceSuffixCue   = regexp.MustCompile(`(?:^|[^0-9a-z])([0-9]{2,6})\s*(元|块|rmb|¥|￥)?\s*(出|收|卖|转)\s*$`)
	reGradeYear        = regexp.MustCompile(`20\d{2}\s*级`)
	reDorm             = regexp.MustCompile(`([0-9]+|[一二三四五六七八九十]+)\s*(舍|栋|号楼|号宿舍楼|号公寓)`)
	reCourseCode       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])([a-z]{2,4}-?[0-9]{3,4}[a-z]?)(?:[^a-z0-9-]|$)`)
	reIdentifierHyp    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])([a-z]{1,6}(?:-[0-9]{2,6}){1,4})(?:[^a-z0-9]|$)`)
	reIdentifierUUID   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reIdentifierDigits = regexp.MustCompile(`(?:^|[^0-9a-z])([0-9]{4,20})(?:[^0-9a-z]|$)`)
	reQuotedDouble     = regexp.MustCompile(`["“]([^"”]{1,80})["”]`)
	reQuotedCJK        = regexp.MustCompile(`[「『]([^」』]{1,80})[」』]`)
	reConditionNew     = regexp.MustCompile(`([1-9])(?:\.(\d))?\s*成新`)
)

var (
	gradeLexicon = map[string]string{
		"大一": "大一", "大二": "大二", "大三": "大三", "大四": "大四",
		"研一": "研一", "研二": "研二", "研三": "研三",
		"博士": "博士", "硕士": "硕士", "本科": "本科", "专科": "专科", "新生": "新生",
	}
	semesterLexicon = map[string]string{
		"上学期": "上", "第一学期": "上", "上半学期": "上",
		"下学期": "下", "第二学期": "下", "下半学期": "下",
		"春季学期": "春季", "春季": "春季", "秋季学期": "秋季", "秋季": "秋季",
	}
	conditionLexicon = map[string]string{
		"全新未拆封": "全新", "未拆封": "全新", "全新": "全新",
		"九九新": "九九新", "九五新": "九五新", "九成新": "九成新",
		"八成新": "八成新", "七成新": "七成新", "六成新": "六成新",
		"二手": "二手", "闲置": "闲置", "有瑕疵": "有瑕疵", "轻微使用": "轻微使用", "破损": "破损",
	}
	statusLexicon = map[string]string{
		"已售": "已售", "已售出": "已售", "已出": "已售", "售出": "已售", "已卖": "已售", "已转让": "已售",
		"已解决": "已解决", "已完成": "已解决", "已找到": "已解决", "已领": "已解决",
		"已过期": "已过期", "已截止": "已过期", "过期": "已过期", "截止": "已过期",
		"在售": "在售", "待售": "在售", "未售": "在售", "未出": "在售",
		"进行中": "进行中", "未解决": "未解决",
	}
	timeLexicon = map[string]string{
		"今天": "今天", "明天": "明天", "后天": "后天", "昨天": "昨天", "前天": "前天",
		"本周末": "本周末", "下周末": "下周末", "周末": "周末",
		"本周": "本周", "这周": "本周", "下周": "下周", "上周": "上周",
		"周一": "周一", "周二": "周二", "周三": "周三", "周四": "周四", "周五": "周五", "周六": "周六", "周日": "周日", "周天": "周日",
		"星期一": "周一", "星期二": "周二", "星期三": "周三", "星期四": "周四", "星期五": "周五", "星期六": "周六", "星期天": "周日", "星期日": "周日",
		"上午": "上午", "下午": "下午", "中午": "中午", "早上": "早上", "早晨": "早上", "凌晨": "凌晨", "傍晚": "傍晚",
		"晚上": "晚上", "今晚": "今晚", "明晚": "明晚", "昨晚": "昨晚",
		"期末": "期末", "期中": "期中", "寒假": "寒假", "暑假": "暑假", "本月": "本月", "下月": "下月", "上月": "上月",
	}
	buildingLexicon = map[string]string{
		"图书馆": "图书馆", "食堂": "食堂", "教学楼": "教学楼", "实验楼": "实验楼", "操场": "操场",
		"体育馆": "体育馆", "快递站": "快递站", "校医院": "校医院", "行政楼": "行政楼",
		"澡堂": "澡堂", "浴室": "浴室", "洗衣房": "洗衣房", "打印店": "打印店",
		"东区": "东区", "西区": "西区", "南区": "南区", "北区": "北区",
	}
	intentLexicon = []struct {
		intent  string
		phrases []string
	}{
		{IntentLostFound, []string{"失物招领", "招领", "寻物", "认领", "遗失", "丢失", "丢了", "捡到", "谁丢", "寻回"}},
		{IntentCarpool, []string{"拼车", "顺风车", "搭车", "拼个车", "一起回家", "回家拼车"}},
		{IntentTeam, []string{"组队", "约球", "三缺一", "找搭子", "搭子", "一起打", "来人", "缺人", "组个", "队友"}},
		{IntentBuy, []string{"求购", "求收", "收购", "想买", "谁有", "哪里买", "求一个", "求个", "求台", "求辆", "求本", "收个", "收台", "收辆", "有人出"}},
		{IntentSell, []string{"出售", "转让", "转手", "卖出", "闲置出", "低价出", "便宜出", "清仓", "甩卖", "出个", "出手", "出让", "出闲置", "转出"}},
		{IntentHelp, []string{"求助", "怎么办", "怎么", "如何", "请问", "哪里办", "咨询", "报修", "维修", "怎么修", "有没有人知道", "问一下", "求问"}},
		{IntentDiscussion, []string{"推荐", "测评", "评价", "怎么样", "值得", "讨论", "分享", "经验", "避雷", "安利", "好不好", "哪个好", "听说"}},
	}
	negationCuePatterns = []struct {
		cue     string
		pattern string
	}{
		{"不想要", "bu_xiang_yao"}, {"不需要", "bu_xu_yao"}, {"不要买", "bu_yao_mai"},
		{"不要", "bu_yao"}, {"不收", "bu_shou"}, {"不找", "bu_zhao"}, {"拒绝", "ju_jue"},
		{"排除", "pai_chu"}, {"别要", "bie_yao"}, {"别给我", "bie_gei_wo"},
	}
)

// AnalyzeQuery extracts structured constraints, negations, intent, dictionary
// expansions, pinyin/typo suggestions and the routing decision. It never
// panics: unexpected processing errors fall back to literal-only semantics
// using the original query text.
func AnalyzeQuery(keyword string, dict *Dictionary, cfg Config, now time.Time) (analysis QueryAnalysis) {
	e := cfg.Effective()
	if dict == nil {
		dict = DefaultDictionary()
	}
	original := strings.TrimSpace(keyword)
	analysis = QueryAnalysis{
		Original: original, Normalized: NormalizeQuery(original), LiteralKeyword: original,
		Intent: IntentOther, Route: RouteStandard, RouteReason: "default",
		DictionaryVersion: dict.Version, DictionaryDigest: dict.Digest,
		RerankAllowed: e.RerankEnabled, AnalyzedAt: now.UTC().Format("2006-01-02T15:04:05Z"),
	}
	defer func() {
		if r := recover(); r != nil {
			analysis = QueryAnalysis{
				Original: original, Normalized: NormalizeQuery(original), LiteralKeyword: original,
				Intent: IntentOther, Route: RouteStandard, RouteReason: "extraction_fallback",
				DictionaryVersion: dict.Version, DictionaryDigest: dict.Digest,
				LiteralFallback: true, SemanticEnabled: true, RerankAllowed: e.RerankEnabled,
				SemanticMaxDist: e.MaxCosineDistance, AnalyzedAt: now.UTC().Format("2006-01-02T15:04:05Z"),
			}
		}
	}()
	if original == "" {
		analysis.LiteralFallback = true
		analysis.RouteReason = "empty"
		return analysis
	}
	normalized := normalizePhase2(original)
	analysis.Normalized = normalized
	// Main literal matching keeps the original keyword untouched so phase-two
	// NFKC/traditional normalization can never break an authoritative exact
	// match. Normalization, dictionary expansion and pinyin supplements feed
	// only the understanding and supplemental-recall paths.
	analysis.LiteralKeyword = original
	// Quotes and structured understanding are independently gated by
	// UnderstandingEnabled so enabling only rerank/dictionary never turns on
	// extraction/routing side effects.
	if e.UnderstandingEnabled {
		// Quotes: use the inner phrase as the authoritative literal keyword and
		// remember the raw phrase for routing/rerank.
		if m := reQuotedDouble.FindStringSubmatch(original); len(m) == 2 {
			analysis.QuotedPhrase = strings.TrimSpace(m[1])
		} else if m := reQuotedDouble.FindStringSubmatch(normalized); len(m) == 2 {
			analysis.QuotedPhrase = strings.TrimSpace(m[1])
		} else if m := reQuotedCJK.FindStringSubmatch(original); len(m) == 2 {
			analysis.QuotedPhrase = strings.TrimSpace(m[1])
		} else if m := reQuotedCJK.FindStringSubmatch(normalized); len(m) == 2 {
			analysis.QuotedPhrase = strings.TrimSpace(m[1])
		}
		if analysis.QuotedPhrase != "" {
			analysis.LiteralKeyword = analysis.QuotedPhrase
		}
		analysis.Structured = ExtractStructured(normalized)
		analysis.Negations = ExtractNegations(normalized)
		analysis.Intent = ClassifyIntent(normalized)
	}

	if e.DictionaryEnabled {
		analysis.DictionaryMatches = dict.DictionaryMatch(normalized, 8)
		analysis.KnownCoverage = dictionaryCoverage(normalized, analysis.DictionaryMatches)
		// Pinyin / typo hints. Short fragments (single rune) are never expanded.
		if IsASCIILetters(normalized) {
			analysis.PinyinTokens = asciiLetterTokens(normalized)
			analysis.PinyinMatches = dict.MatchPinyin(normalized, e.MaxExpansions)
		}
		typoTerms := dict.TypoSuggestion(normalized, analysis.DictionaryMatches, 1)
		for _, term := range typoTerms {
			analysis.SuggestedTerms = appendUniqueString(analysis.SuggestedTerms, term)
		}
		for _, pm := range analysis.PinyinMatches {
			if pm.Entry.Standard != "" && !strings.Contains(normalized, pm.Entry.Standard) {
				analysis.SuggestedTerms = appendUniqueString(analysis.SuggestedTerms, pm.Entry.Standard)
			}
			if len(analysis.SuggestedTerms) >= 3 {
				break
			}
		}
		if len(analysis.SuggestedTerms) > 0 {
			// FeedPage.suggestion is bounded to 100 runes by the closed public
			// DTO; truncate here so long dictionary entries never turn a valid
			// search into a malformed-response 503.
			analysis.Suggestion = truncateRunes(joinLimited(analysis.SuggestedTerms, 2, " "), 100)
		}
		analysis.Expansions = buildExpansions(e, dict, analysis)
	}
	if e.UnderstandingEnabled || e.DictionaryEnabled {
		analysis.RecallTerms = buildRecallTerms(e, dict, analysis)
	}

	// Route selection. Identifier/code queries keep exact priority and skip
	// semantic/rerank; quoted phrases prioritize literal phrase matching;
	// garbage only uses literal fallback; long natural queries use semantic +
	// rerank; short/broad queries tighten the semantic threshold.
	analysis.Route = RouteStandard
	analysis.RouteReason = "standard"
	if !e.UnderstandingEnabled {
		analysis.RouteReason = "understanding_disabled"
	} else {
		switch {
		case len(analysis.Structured.Identifiers) > 0 || len(analysis.Structured.CourseCodes) > 0 || identifierKeyword(normalized):
			analysis.Route = RouteIdentifier
			analysis.RouteReason = "identifier_or_code"
		case analysis.QuotedPhrase != "":
			analysis.Route = RoutePhrase
			analysis.RouteReason = "quoted_phrase"
		case looksGarbage(normalized):
			analysis.Route = RouteGarbage
			analysis.RouteReason = "explicit_noise"
		case utf8.RuneCountInString(normalized) >= e.LongQueryRunes:
			analysis.Route = RouteLongNatural
			analysis.RouteReason = "long_natural_sentence"
		case hasHan(normalized) && utf8.RuneCountInString(normalized) <= e.ShortQueryRunes:
			analysis.Route = RouteShortBroad
			analysis.RouteReason = "short_broad"
		}
	}

	analysis.SemanticMaxDist = e.MaxCosineDistance
	analysis.SemanticEnabled = true
	analysis.RerankAllowed = e.RerankEnabled
	switch analysis.Route {
	case RouteIdentifier, RouteGarbage:
		analysis.SemanticEnabled = false
		analysis.RerankAllowed = false
		analysis.SemanticMaxDist = 0
		// Exact/identifier and explicit-noise routes never expand: arbitrary
		// synonym or typo expansion would create false recall for codes/garbage.
		analysis.Expansions = nil
		analysis.RecallTerms = nil
		analysis.SuggestedTerms = nil
		analysis.Suggestion = ""
	case RouteShortBroad:
		analysis.SemanticMaxDist = e.MaxCosineDistance * e.ShortRouteDistanceFactor
	}
	if !e.RerankEnabled {
		analysis.RerankAllowed = false
	}
	return analysis
}

// normalizePhase2 normalizes phase-two understanding text: NFKC,
// traditional-to-simplified, Unicode lower, whitespace collapse and trim.
// Phase-one NormalizeQuery is intentionally unchanged so content hashes and
// literal matching semantics stay stable.
// NormalizePhase2Query exposes production query normalization (NFKC,
// traditional-to-simplified, Unicode lower, whitespace collapse) for frozen
// asset validation and deterministic generators.
func NormalizePhase2Query(s string) string { return normalizePhase2(s) }

func normalizePhase2(s string) string {
	s = strings.TrimSpace(s)
	s = norm.NFKC.String(s)
	s = SimplifyChinese(s)
	s = NormalizeText(s)
	return s
}

func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

func appendUniqueString(in []string, v string) []string {
	if v == "" {
		return in
	}
	for _, x := range in {
		if x == v {
			return in
		}
	}
	return append(in, v)
}

func joinLimited(items []string, max int, sep string) string {
	if len(items) > max {
		items = items[:max]
	}
	return strings.Join(items, sep)
}

func asciiLetterTokens(s string) []string {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !(r >= 'a' && r <= 'z') })
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func buildExpansions(e Config, dict *Dictionary, a QueryAnalysis) []Expansion {
	out := make([]Expansion, 0, e.MaxExpansions)
	seen := map[string]bool{}
	add := func(term, source string, weight float64) {
		term = NormalizeText(SimplifyChinese(term))
		if term == "" || seen[term] || len(out) >= e.MaxExpansions || isNegatedTerm(a, term) {
			return
		}
		if term == a.Normalized {
			return
		}
		// Never expand a single-character fragment: too broad.
		if utf8.RuneCountInString(term) < 2 {
			return
		}
		seen[term] = true
		out = append(out, Expansion{Term: term, Weight: weight, Source: source})
	}
	// Dictionary longest-match expansions first (bounded).
	seenMatch := map[string]bool{}
	for _, m := range a.DictionaryMatches {
		seenMatch[m.Term] = true
	}
	for _, m := range a.DictionaryMatches {
		if m.Entry.Category == "意图" || isNegatedTerm(a, m.Term) || isNegatedTerm(a, m.Entry.Standard) {
			continue
		}
		if len(out) >= e.MaxExpansions {
			break
		}
		for _, term := range append([]string{m.Entry.Standard}, m.Entry.Aliases...) {
			if term == m.Term || isNegatedTerm(a, term) {
				continue
			}
			if strings.Contains(a.Normalized, term) {
				continue
			}
			add(term, "dictionary", e.ExpansionWeight)
			if len(out) >= e.MaxExpansions {
				break
			}
		}
	}
	// Pinyin matches resolve to the matched entry's standard terms first so
	// every matched dictionary entry is represented within the bounded budget,
	// then aliases if room remains.
	for _, pm := range a.PinyinMatches {
		if len(out) >= e.MaxExpansions {
			break
		}
		add(pm.Entry.Standard, "pinyin", e.TypoWeight)
	}
	for _, pm := range a.PinyinMatches {
		if len(out) >= e.MaxExpansions {
			break
		}
		for _, alias := range pm.Entry.Aliases {
			if len(out) >= e.MaxExpansions {
				break
			}
			add(alias, "pinyin", e.TypoWeight)
		}
	}
	for _, term := range a.SuggestedTerms {
		if len(out) >= e.MaxExpansions {
			break
		}
		add(term, "typo", e.TypoWeight)
	}
	return out
}

func isNegatedTerm(a QueryAnalysis, term string) bool {
	term = normalizePhase2(term)
	if term == "" {
		return false
	}
	for _, n := range a.Negations {
		if n.Normalized == term || n.Term == term {
			return true
		}
	}
	return false
}

// ContentRecallGroup is one non-intent dictionary content match in the query
// and the bounded recall terms generated for that match. Multi-content
// dictionary queries require candidates to cover every group instead of
// accumulating an alias-inflated total hit count.
type ContentRecallGroup struct {
	MatchTerm string
	Terms     []string
}

// ContentRecallGroups returns the non-intent, non-negated dictionary content
// matches in query order, each carrying the normalized recall terms that were
// actually admitted to analysis.RecallTerms for that match.
func ContentRecallGroups(analysis QueryAnalysis) []ContentRecallGroup {
	recall := make(map[string]bool, len(analysis.RecallTerms))
	for _, rt := range analysis.RecallTerms {
		if term := normalizePhase2(rt.Term); term != "" {
			recall[term] = true
		}
	}
	out := make([]ContentRecallGroup, 0, len(analysis.DictionaryMatches))
	for _, m := range analysis.DictionaryMatches {
		if m.Entry.Category == "意图" {
			continue
		}
		if isNegatedTerm(analysis, m.Term) || isNegatedTerm(analysis, m.Entry.Standard) {
			continue
		}
		group := ContentRecallGroup{MatchTerm: normalizePhase2(m.Term), Terms: make([]string, 0, 1+len(m.Entry.Aliases))}
		seen := map[string]bool{}
		add := func(raw string) {
			term := normalizePhase2(raw)
			if term == "" || len([]rune(term)) < 2 || seen[term] || !recall[term] || isNegatedTerm(analysis, term) {
				return
			}
			seen[term] = true
			group.Terms = append(group.Terms, term)
		}
		add(m.Term)
		if m.Entry.Standard != m.Term {
			add(m.Entry.Standard)
		}
		for _, alias := range m.Entry.Aliases {
			if alias == m.Term || alias == m.Entry.Standard {
				continue
			}
			add(alias)
		}
		out = append(out, group)
	}
	return out
}

// ContentRecallGroupsCovered reports whether matched has at least one term
// from every content group. Groups without admitted recall terms cannot be
// covered.
func ContentRecallGroupsCovered(groups []ContentRecallGroup, matched func(term string) bool) bool {
	if len(groups) == 0 {
		return false
	}
	for _, group := range groups {
		covered := false
		for _, term := range group.Terms {
			if matched(term) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// buildRecallTerms collects bounded supplemental recall terms: content
// dictionary matches and structured values first (excluding intent words and
// negated terms), then bounded dictionary/pinyin/typo expansions. These are
// low-weight recall hints; they never replace the authoritative literal path.
func buildRecallTerms(e Config, dict *Dictionary, a QueryAnalysis) []Expansion {
	maxTerms := e.MaxExpansions * 2
	if maxTerms < 6 {
		maxTerms = 6
	}
	out := make([]Expansion, 0, maxTerms)
	seen := map[string]bool{}
	add := func(term, source string, weight float64) {
		term = normalizePhase2(term)
		if term == "" || len([]rune(term)) < 2 || seen[term] || isNegatedTerm(a, term) {
			return
		}
		if len(out) >= maxTerms {
			return
		}
		seen[term] = true
		out = append(out, Expansion{Term: term, Source: source, Weight: weight})
	}
	for _, m := range a.DictionaryMatches {
		if m.Entry.Category == "意图" {
			continue
		}
		// Surface term, standard form and sibling aliases are all bounded
		// recall hints so standard<->alias<->alias recall is bidirectional
		// (e.g. document 高数笔记, query 高等数学/微积分). Every non-intent
		// match is visited in query order (an intent word such as 求购 at the
		// start must not skip the following content term); maxTerms bounds
		// the total. The SQL prefilter is bounded by candidate LIMIT and the
		// final C Gate re-verifies content.
		add(m.Term, "match", 0.5)
		if m.Entry.Standard != m.Term {
			add(m.Entry.Standard, "match", 0.3)
		}
		for _, alias := range m.Entry.Aliases {
			if alias == m.Term || alias == m.Entry.Standard {
				continue
			}
			add(alias, "alias", 0.35)
		}
	}
	for _, tag := range a.Structured.Tags {
		val := ""
		switch {
		case strings.HasPrefix(tag, "condition:"):
			val = strings.TrimPrefix(tag, "condition:")
		case strings.HasPrefix(tag, "building:"):
			val = strings.TrimPrefix(tag, "building:")
		case strings.HasPrefix(tag, "status:"):
			val = strings.TrimPrefix(tag, "status:")
		case strings.HasPrefix(tag, "grade:"):
			val = strings.TrimPrefix(tag, "grade:")
		case strings.HasPrefix(tag, "semester:"):
			val = semesterSurfaceTerm(strings.TrimPrefix(tag, "semester:"))
		case strings.HasPrefix(tag, "course_code:"):
			val = strings.TrimPrefix(tag, "course_code:")
		}
		if val != "" {
			add(val, "structured", 0.5)
		}
	}
	for _, ex := range a.Expansions {
		// Keep dictionary expansions as bounded recall hints too (deduped with
		// the surface/standard/alias entries above); otherwise a query whose
		// first dictionary match is an intent word loses its content recall.
		add(ex.Term, ex.Source, ex.Weight)
	}
	return out
}

func semesterSurfaceTerm(canonical string) string {
	switch canonical {
	case "上":
		return "上学期"
	case "下":
		return "下学期"
	case "春季":
		return "春季学期"
	case "秋季":
		return "秋季学期"
	}
	return canonical
}

func dictionaryCoverage(normalized string, matches []Match) float64 {
	runes := []rune(normalized)
	total, covered := 0, 0
	coveredPos := make([]bool, len(runes))
	for _, m := range matches {
		for i := m.Start; i < m.End && i < len(coveredPos); i++ {
			coveredPos[i] = true
		}
	}
	for i, r := range runes {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		total++
		if coveredPos[i] {
			covered++
		}
	}
	if total == 0 {
		return 0
	}
	return float64(covered) / float64(total)
}

func looksGarbage(normalized string) bool {
	if normalized == "" {
		return true
	}
	runes := []rune(normalized)
	effective, symbols, bad := 0, 0, 0
	for _, r := range runes {
		switch {
		case unicode.IsSpace(r):
			continue
		case r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Co, r) || unicode.Is(unicode.Cs, r) || unicode.Is(unicode.Cf, r):
			bad++
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			effective++
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			symbols++
		default:
			bad++
		}
	}
	if effective == 0 || bad > 0 {
		return true
	}
	if effective <= 1 && float64(symbols)/float64(effective+symbols) >= 0.8 {
		return true
	}
	total := len(runes)
	if total == 0 {
		return true
	}
	maxRun, runLen := 1, 1
	for i := 1; i < total; i++ {
		if runes[i] == runes[i-1] {
			runLen++
			if runLen > maxRun {
				maxRun = runLen
			}
		} else {
			runLen = 1
		}
	}
	if maxRun >= 4 {
		return true
	}
	if total >= 6 {
		for period := 1; period <= 4 && period*2 < total; period++ {
			matches := 0
			for i := period; i < total; i++ {
				if runes[i] == runes[i%period] {
					matches++
				}
			}
			if matches >= total-period-1 {
				return true
			}
		}
		unique := map[rune]bool{}
		for _, r := range runes {
			if !unicode.IsSpace(r) {
				unique[r] = true
			}
		}
		if total >= 8 && float64(len(unique))/float64(total) <= 0.34 {
			return true
		}
	}
	lower := strings.ToLower(normalized)
	for _, row := range []string{"qwertyuiop", "asdfghjkl", "zxcvbnm"} {
		for _, tok := range strings.FieldsFunc(lower, func(r rune) bool { return !(r >= 'a' && r <= 'z') }) {
			if len(tok) >= 3 && strings.Contains(row, tok) {
				return true
			}
		}
	}
	noiseWords := map[string]bool{"lorem": true, "ipsum": true, "dolor": true, "gibberish": true, "foo": true, "bar": true, "baz": true, "qux": true}
	tokens := strings.FieldsFunc(lower, func(r rune) bool { return !(r >= 'a' && r <= 'z') })
	if len(tokens) > 0 {
		noise, repeated := 0, 0
		seen := map[string]int{}
		for _, tok := range tokens {
			if noiseWords[tok] {
				noise++
			}
			hasVowel := strings.ContainsAny(tok, "aeiouy")
			if len(tok) >= 4 && !hasVowel {
				noise++
			}
			seen[tok]++
			if seen[tok] >= 3 && len(tok) >= 3 {
				repeated++
			}
		}
		if len(tokens) >= 2 && noise >= 2 {
			return true
		}
		if len(tokens) == 1 && noiseWords[tokens[0]] {
			return true
		}
		if repeated > 0 && repeated*2 >= len(tokens) {
			return true
		}
	}
	if total >= 64 {
		unique := map[rune]bool{}
		for _, r := range runes {
			if !unicode.IsSpace(r) {
				unique[r] = true
			}
		}
		if float64(len(unique))/float64(total) < 0.2 {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, p := range suffixes {
		if strings.HasSuffix(s, p) {
			return true
		}
	}
	return false
}

func isYearValue(s string) bool {
	if len(s) != 4 {
		return false
	}
	var y int
	if _, err := fmt.Sscanf(s, "%d", &y); err != nil {
		return false
	}
	return y >= 1900 && y <= 2100
}

// localPriceCue checks only the immediate clause around a numeric range so a
// distant budget word cannot turn "3-4人拼单" into a price range.
func localPriceCue(normalized string, start, end int) bool {
	before := []rune(normalized[:start])
	for i := len(before) - 1; i >= 0; i-- {
		if unicode.IsSpace(before[i]) || unicode.IsPunct(before[i]) {
			before = before[i+1:]
			break
		}
	}
	if len(before) > 8 {
		before = before[len(before)-8:]
	}
	after := []rune(normalized[end:])
	for i, r := range after {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			after = after[:i]
			break
		}
	}
	if len(after) > 6 {
		after = after[:6]
	}
	near := string(before) + "|" + string(after)
	for _, cue := range []string{"预算", "价格", "售价", "价位", "费用", "定价", "标价", "元", "块", "¥", "￥", "rmb", "以内", "以下", "不超过", "最多", "低于", "小于", "控制"} {
		if strings.Contains(near, cue) {
			return true
		}
	}
	return false
}

// --- Structured extraction ---

// ExtractStructured applies deterministic rules for price/budget, grade,
// semester, condition, status, time, building/dorm, course code and
// identifiers. Results are canonicalized so evaluation and ranking agree.
func ExtractStructured(normalized string) StructuredExtraction {
	var out StructuredExtraction
	addTag := func(tag string) {
		for _, x := range out.Tags {
			if x == tag {
				return
			}
		}
		out.Tags = append(out.Tags, tag)
	}
	addUnique := func(dst *[]string, vals ...string) {
		for _, v := range vals {
			if v == "" {
				continue
			}
			found := false
			for _, x := range *dst {
				if x == v {
					found = true
					break
				}
			}
			if !found {
				*dst = append(*dst, v)
			}
		}
	}
	maskSpans := make([][2]int, 0, 8)
	overlapsMasked := func(start, end int) bool {
		for _, sp := range maskSpans {
			if start < sp[1] && end > sp[0] {
				return true
			}
		}
		return false
	}
	addMask := func(start, end int) { maskSpans = append(maskSpans, [2]int{start, end}) }
	runeOffsets := make([]int, 0, utf8.RuneCountInString(normalized)+1)
	for i := range normalized {
		runeOffsets = append(runeOffsets, i)
	}
	runeOffsets = append(runeOffsets, len(normalized))
	byteToRune := func(b int) int {
		idx := sort.SearchInts(runeOffsets, b)
		if idx > len(runeOffsets)-1 {
			idx = len(runeOffsets) - 1
		}
		return idx
	}

	// Identifiers first so trailing digits of HN-2026-0001 are not mistaken
	// for a price or course code.
	for _, loc := range reIdentifierUUID.FindAllStringIndex(normalized, -1) {
		addUnique(&out.Identifiers, strings.ToUpper(normalized[loc[0]:loc[1]]))
		addTag("identifier:" + strings.ToUpper(normalized[loc[0]:loc[1]]))
		addMask(byteToRune(loc[0]), byteToRune(loc[1]))
	}
	// Course codes before generic hyphenated identifiers so PHYS-101 is a
	// course code while HN-2026-0001 stays an order/record identifier.
	for _, loc := range reCourseCode.FindAllStringSubmatchIndex(normalized, -1) {
		start, end := loc[2], loc[3]
		if overlapsMasked(byteToRune(start), byteToRune(end)) {
			continue
		}
		val := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(normalized[start:end], " ", ""), "-", ""))
		addUnique(&out.CourseCodes, val)
		addTag("course_code:" + val)
		addMask(byteToRune(start), byteToRune(end))
	}
	for _, loc := range reIdentifierHyp.FindAllStringSubmatchIndex(normalized, -1) {
		start, end := loc[2], loc[3]
		val := strings.ToUpper(normalized[start:end])
		if overlapsMasked(byteToRune(start), byteToRune(end)) {
			continue
		}
		addUnique(&out.Identifiers, val)
		addTag("identifier:" + val)
		addMask(byteToRune(start), byteToRune(end))
	}
	for _, loc := range reIdentifierDigits.FindAllStringSubmatchIndex(normalized, -1) {
		start, end := loc[2], loc[3]
		if overlapsMasked(byteToRune(start), byteToRune(end)) {
			continue
		}
		// Numeric quantities (prices, dates, grades, dorm numbers, counts,
		// years in phrases like 2026考研) are not identifiers. Only standalone
		// or explicitly coded values survive this local guard.
		afterStr := normalized[end:]
		afterRunes := []rune(afterStr)
		beforeStr := normalized[:start]
		beforeRunes := []rune(beforeStr)
		if len(afterRunes) > 0 && strings.ContainsRune("元块级年月日号栋舍楼点分折成岁个件台本辆张门班期周出收卖转租求换借:：/-", afterRunes[0]) {
			continue
		}
		if hasAnyPrefix(afterStr, "以内", "以下", "以上", "起", "左右", "出", "收", "卖", "转", "租", "求购", "出售", "转让") {
			continue
		}
		val := normalized[start:end]
		if isYearValue(val) && hasAnyPrefix(afterStr, "考研", "高考", "入学", "毕业", "届", "新生", "春季", "秋季", "学期") {
			continue
		}
		if len(beforeRunes) > 0 && strings.ContainsRune("第共约预算不超低高多大满价格售费定押原现标报出", beforeRunes[len(beforeRunes)-1]) {
			continue
		}
		if hasAnySuffix(beforeStr, "预算", "价格", "售价", "价位", "费用", "定金", "押金", "原价", "现价", "标价", "出价", "报价", "最低", "最高", "最多", "不超过", "不高于", "低于", "小于", "控制在", "入手", "只需", "只要") {
			continue
		}
		// Skip ranges such as 20-50 or 7:30 (surrounded by range punctuation).
		if len(afterRunes) >= 2 && (afterRunes[0] == '-' || afterRunes[0] == '~' || afterRunes[0] == ':' || afterRunes[0] == '：') {
			continue
		}
		if len(beforeRunes) > 0 && (beforeRunes[len(beforeRunes)-1] == '-' || beforeRunes[len(beforeRunes)-1] == '~' || beforeRunes[len(beforeRunes)-1] == ':' || beforeRunes[len(beforeRunes)-1] == '：') {
			continue
		}
		addUnique(&out.Identifiers, val)
		addTag("identifier:" + val)
		addMask(byteToRune(start), byteToRune(end))
	}

	// Grade: explicit words and YYYY级.
	for _, loc := range reGradeYear.FindAllStringIndex(normalized, -1) {
		val := strings.ReplaceAll(normalized[loc[0]:loc[1]], " ", "")
		if !overlapsMasked(byteToRune(loc[0]), byteToRune(loc[1])) {
			addUnique(&out.Grades, val)
			addTag("grade:" + val)
		}
	}
	for _, term := range scanLexiconLongest(normalized, gradeLexicon, nil) {
		if v, ok := gradeLexicon[term.raw]; ok {
			addUnique(&out.Grades, v)
			addTag("grade:" + v)
		}
	}

	// Semester / time / building lexicons (longest-match scan, non-overlap).
	scanLexicon := func(lex map[string]string, dst *[]string, tagPrefix string, canonical func(string, string) string) {
		used := make([]bool, utf8.RuneCountInString(normalized))
		terms := make([]string, 0, len(lex))
		for k := range lex {
			terms = append(terms, k)
		}
		sort.SliceStable(terms, func(i, j int) bool {
			if utf8.RuneCountInString(terms[i]) != utf8.RuneCountInString(terms[j]) {
				return utf8.RuneCountInString(terms[i]) > utf8.RuneCountInString(terms[j])
			}
			return terms[i] < terms[j]
		})
		for pos := 0; pos < len(used); {
			matched := ""
			matchedLen := 0
			for _, term := range terms {
				l := utf8.RuneCountInString(term)
				if l == 0 || pos+l > len(used) {
					continue
				}
				r := []rune(normalized)
				if string(r[pos:pos+l]) == term && !anyTrue(used[pos:pos+l]) {
					matched = term
					matchedLen = l
					break
				}
			}
			if matched == "" {
				pos++
				continue
			}
			for i := pos; i < pos+matchedLen; i++ {
				used[i] = true
			}
			val := lex[matched]
			if canonical != nil {
				val = canonical(matched, val)
			}
			addUnique(dst, val)
			addTag(tagPrefix + ":" + val)
			pos += matchedLen
		}
	}
	scanLexicon(semesterLexicon, &out.Semesters, "semester", nil)
	scanLexicon(timeLexicon, &out.Times, "time", nil)
	// Date / clock patterns.
	for _, pat := range []struct {
		re *regexp.Regexp
		fn func(string) string
	}{
		{regexp.MustCompile(`(\d{1,2})月(\d{1,2})[日号]`), func(s string) string { return s[:len(s)-len("号")] + "日" }},
		{regexp.MustCompile(`(\d{1,2})[:：](\d{2})`), func(s string) string { return strings.ReplaceAll(s, "：", ":") }},
		{regexp.MustCompile(`(\d{1,2})点(半)?`), func(s string) string { return s }},
	} {
		for _, m := range pat.re.FindAllString(normalized, -1) {
			val := pat.fn(m)
			if pat.re.String() == `(\d{1,2})月(\d{1,2})[日号]` {
				// Normalize month/day separators.
				mm := regexp.MustCompile(`(\d{1,2})月(\d{1,2})[日号]`).FindStringSubmatch(m)
				if len(mm) == 3 {
					val = mm[1] + "月" + mm[2] + "日"
				}
			}
			addUnique(&out.Times, val)
			addTag("time:" + val)
		}
	}
	for _, term := range scanLexiconLongest(normalized, buildingLexicon, nil) {
		if v, ok := buildingLexicon[term.raw]; ok {
			addUnique(&out.Buildings, v)
			addTag("building:" + v)
		}
	}
	for _, loc := range reDorm.FindAllStringSubmatch(normalized, -1) {
		if len(loc) < 3 {
			continue
		}
		num := parseChineseNumber(loc[1])
		if num == "" {
			continue
		}
		suffix := "舍"
		switch loc[2] {
		case "栋", "号楼", "号宿舍楼", "号公寓":
			suffix = "号楼"
		}
		val := num + suffix
		addUnique(&out.Buildings, val)
		addTag("building:" + val)
	}

	// Conditions (lexicon + NL成新 pattern).
	scanTerms := func(lex map[string]string, dst *[]string, tagPrefix string) {
		used := make([]bool, utf8.RuneCountInString(normalized))
		terms := make([]string, 0, len(lex))
		for k := range lex {
			terms = append(terms, k)
		}
		sort.SliceStable(terms, func(i, j int) bool {
			if utf8.RuneCountInString(terms[i]) != utf8.RuneCountInString(terms[j]) {
				return utf8.RuneCountInString(terms[i]) > utf8.RuneCountInString(terms[j])
			}
			return terms[i] < terms[j]
		})
		runes := []rune(normalized)
		for pos := 0; pos < len(runes); {
			matched := ""
			matchedLen := 0
			for _, term := range terms {
				l := utf8.RuneCountInString(term)
				if l == 0 || pos+l > len(runes) {
					continue
				}
				if string(runes[pos:pos+l]) == term && !anyTrue(used[pos:pos+l]) {
					matched, matchedLen = term, l
					break
				}
			}
			if matched == "" {
				pos++
				continue
			}
			// Avoid extracting "过期" from date-like contexts? covered by lexicon.
			for i := pos; i < pos+matchedLen; i++ {
				used[i] = true
			}
			val := lex[matched]
			addUnique(dst, val)
			addTag(tagPrefix + ":" + val)
			pos += matchedLen
		}
	}
	// Condition lexicon must be matched before 成新 regex; map 9成新.
	scanTerms(conditionLexicon, &out.Conditions, "condition")
	for _, loc := range reConditionNew.FindAllStringSubmatch(normalized, -1) {
		whole := loc[0]
		num := loc[1]
		if loc[2] != "" {
			switch num + "." + loc[2] {
			case "9.5":
				addUnique(&out.Conditions, "九五新")
				addTag("condition:九五新")
			default:
				// e.g. 8.5成新 -> 八五新? Keep canonical 八成新 fallback.
				addUnique(&out.Conditions, chineseDigit(num)+"成新")
				addTag("condition:" + chineseDigit(num) + "成新")
			}
		} else {
			val := chineseDigit(num) + "成新"
			switch num {
			case "9":
				val = "九成新"
			case "8":
				val = "八成新"
			case "7":
				val = "七成新"
			case "6":
				val = "六成新"
			case "1", "2", "3", "4", "5":
				val = chineseDigit(num) + "成新"
			}
			// "全新" digit 0 not matched by [1-9].
			addUnique(&out.Conditions, val)
			addTag("condition:" + val)
		}
		_ = whole
	}

	// Status.
	scanTerms(statusLexicon, &out.Statuses, "status")

	// Price parsing: ranges, suffix/prefix bounds, then single currency amount.
	parseMoney := func(s string) (float64, bool) {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false
		}
		if v, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
			return v, true
		}
		return parseChineseMoney(s)
	}
	moneySeen := false
	recordPrice := func(minV, maxV *float64) {
		if minV != nil {
			if out.PriceMin == nil || *minV > *out.PriceMin {
				out.PriceMin = minV
			}
			addTag("price:min=" + formatMoney(*minV))
			moneySeen = true
		}
		if maxV != nil {
			if out.PriceMax == nil || *maxV < *out.PriceMax {
				out.PriceMax = maxV
			}
			addTag("price:max=" + formatMoney(*maxV))
			moneySeen = true
		}
	}
	for _, loc := range rePriceRange.FindAllStringSubmatchIndex(normalized, -1) {
		m := make([]string, len(loc)/2)
		for i := range m {
			if loc[2*i] >= 0 {
				m[i] = normalized[loc[2*i]:loc[2*i+1]]
			}
		}
		// Require explicit currency or a *local* price cue near the range;
		// otherwise "3-4人拼单，预算50元" misreads 3-4 as a price range.
		hasCurrency := m[3] != ""
		hasLocalCue := localPriceCue(normalized, loc[0], loc[1])
		if !hasCurrency && !hasLocalCue {
			continue
		}
		// Guard suffix not followed by 成/号/楼/月/日/点/岁/级.
		after := []rune(normalized[loc[1]:])
		if len(after) > 0 {
			switch after[0] {
			case '成', '号', '楼', '月', '日', '点', '岁', '级', '舍', '栋', '人', '个', '件', '台', '次', '天':
				continue
			}
		}
		a, ok1 := parseMoney(m[1])
		b, ok2 := parseMoney(m[2])
		if !ok1 || !ok2 || a > b {
			continue
		}
		lo, hi := a, b
		recordPrice(&lo, &hi)
	}
	priceRangeMatched := moneySeen
	for _, re := range []struct {
		re  *regexp.Regexp
		max bool
	}{{rePriceMaxSuffix, true}, {rePriceMaxPrefix, true}, {rePriceMinSuffix, false}, {rePriceMinPrefix, false}} {
		for _, m := range re.re.FindAllStringSubmatch(normalized, -1) {
			if len(m) < 2 {
				continue
			}
			// Skip values already part of a range match (same full text).
			if priceRangeMatched && strings.Contains(re.re.FindString(normalized), "-") {
				// no-op; separate matches coexist
			}
			if idx := strings.Index(normalized, m[0]); idx >= 0 && idx+len(m[0]) < len(normalized) {
				next := []rune(normalized[idx+len(m[0]):])
				if len(next) > 0 && (next[0] == '-' || next[0] == '~' || next[0] == '—' || next[0] == '到' || next[0] == '至') {
					continue
				}
			}
			v, ok := parseMoney(m[1])
			if !ok {
				continue
			}
			// "一起"/"一起拼车" is a word, not a price floor. Require a
			// currency marker or an Arabic multi-digit number before 起.
			if !re.max && strings.Contains(m[0], "起") && !strings.ContainsAny(m[0], "元块¥￥rmb") {
				arabic := m[1]
				if len(arabic) < 2 || arabic[0] < '0' || arabic[0] > '9' {
					continue
				}
			}
			val := v
			if re.max {
				recordPrice(nil, &val)
			} else {
				recordPrice(&val, nil)
			}
		}
	}
	if !moneySeen {
		for _, m := range rePriceSingle.FindAllStringSubmatch(normalized, -1) {
			if len(m) < 2 {
				continue
			}
			v, ok := parseMoney(m[1])
			if !ok {
				continue
			}
			val := v
			recordPrice(nil, &val)
			break
		}
	}
	if !moneySeen {
		if m := rePriceSuffixCue.FindStringSubmatch(normalized); len(m) >= 2 {
			if v, ok := parseMoney(m[1]); ok {
				val := v
				recordPrice(nil, &val)
			}
		}
	}
	// Deterministic ordering.
	sort.Strings(out.Tags)
	sort.Strings(out.Grades)
	sort.Strings(out.Semesters)
	sort.Strings(out.Conditions)
	sort.Strings(out.Statuses)
	sort.Strings(out.Times)
	sort.Strings(out.Buildings)
	sort.Strings(out.CourseCodes)
	sort.Strings(out.Identifiers)
	return out
}

// ExtractNegations recognizes Chinese exclusion patterns. It avoids common
// false positives such as 要不要 / 是不是 / 非常 / 外卖.
func ExtractNegations(normalized string) []Negation {
	runes := []rune(normalized)
	out := make([]Negation, 0, 4)
	seen := map[string]bool{}
	add := func(term, pattern string, start, end int) {
		term = strings.TrimSpace(canonicalTerm(term))
		if term == "" || utf8.RuneCountInString(term) < 1 {
			return
		}
		if seen[term] {
			return
		}
		seen[term] = true
		out = append(out, Negation{Term: term, Normalized: normalizePhase2(term), Pattern: pattern, Start: start, End: end})
	}
	// Cue patterns (longest cue first by iterating pre-sorted list).
	for i := 0; i < len(runes); i++ {
		for _, cue := range negationCuePatterns {
			cr := []rune(cue.cue)
			if i+len(cr) > len(runes) || string(runes[i:i+len(cr)]) != cue.cue {
				continue
			}
			// 要不要 / 要…不要 / 是不是 false-positive guards.
			if i > 0 && (cue.cue == "不要" || cue.cue == "不要买") && runes[i-1] == '要' {
				continue
			}
			if cue.cue == "不要" && i > 0 && runes[i-1] == '少' {
				continue
			}
			start := i + len(cr)
			term, end := captureTerm(runes, start)
			if term != "" {
				add(term, cue.pattern, i, end)
			}
		}
	}
	// 非X: skip 非常, 非卖? (非卖品 is not exclusion of 卖).
	for i := 0; i < len(runes); i++ {
		if runes[i] != '非' {
			continue
		}
		if i+1 < len(runes) && runes[i+1] == '常' {
			continue
		}
		start := i + 1
		term, end := captureTerm(runes, start)
		if term != "" && term != "卖品" && term != "会员" {
			add(term, "fei", i, end)
		}
	}
	// 除(了)?X(以外|之外|外)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '除' {
			continue
		}
		start := i + 1
		if start < len(runes) && runes[start] == '了' {
			start++
		}
		// Scan forward until 以外/之外/外/punctuation.
		end := start
		for end < len(runes) && end-start < 12 {
			if isStopPunct(runes[end]) {
				break
			}
			if end > start && (runes[end] == '外' || (runes[end] == '以' && end+1 < len(runes) && runes[end+1] == '外') || (runes[end] == '之' && end+1 < len(runes) && runes[end+1] == '外')) {
				break
			}
			end++
		}
		if end == start || end >= len(runes) {
			continue
		}
		term := string(runes[start:end])
		// Must have a following boundary marker (外/以外/之外) or punctuation.
		hasMarker := false
		scan := end
		if scan < len(runes) && runes[scan] == '以' && scan+1 < len(runes) && runes[scan+1] == '外' {
			hasMarker = true
			scan += 2
		} else if scan < len(runes) && runes[scan] == '之' && scan+1 < len(runes) && runes[scan+1] == '外' {
			hasMarker = true
			scan += 2
		} else if scan < len(runes) && runes[scan] == '外' {
			hasMarker = true
			scan++
		}
		if !hasMarker && scan < len(runes) && isStopPunct(runes[scan]) {
			hasMarker = true
		}
		if !hasMarker {
			continue
		}
		// "外卖" / "除外" without an object are not negations.
		if term == "卖" || term == "" || term == "了" {
			continue
		}
		term = strings.TrimSpace(stripParticles(term))
		if term != "" {
			add(term, "chu_wai", i, scan)
		}
	}
	return out
}

func captureTerm(runes []rune, start int) (string, int) {
	end := start
	for end < len(runes) && end-start < 12 {
		r := runes[end]
		if isStopPunct(r) || unicode.IsSpace(r) {
			break
		}
		end++
	}
	term := stripParticles(string(runes[start:end]))
	// If the captured phrase contains 的 (e.g. 二手的自行车), keep only the
	// modifier before 的 (the excluded attribute term).
	if idx := strings.IndexRune(term, '的'); idx > 0 {
		term = term[:idx]
	}
	return strings.TrimSpace(term), end
}

func stripParticles(s string) string {
	s = strings.TrimSpace(s)
	for _, suffix := range []string{"以后", "之外", "以外", "的", "了", "啊", "呢", "吧", "哦", "呀", "嘛"} {
		if strings.HasSuffix(s, suffix) && utf8.RuneCountInString(s) > utf8.RuneCountInString(suffix) {
			s = strings.TrimSuffix(s, suffix)
		}
	}
	return s
}

func isStopPunct(r rune) bool {
	switch r {
	case ',', '，', '。', '.', '!', '！', '?', '？', ';', '；', '、', ':', '：', '(', '（', ')', '）', '[', ']', '\n', '\t', '|', '/':
		return true
	}
	return false
}

func canonicalTerm(term string) string {
	normalized := normalizePhase2(term)
	if v, ok := conditionLexicon[normalized]; ok {
		return v
	}
	if v, ok := statusLexicon[normalized]; ok {
		return v
	}
	if v, ok := gradeLexicon[normalized]; ok {
		return v
	}
	if v, ok := timeLexicon[normalized]; ok {
		return v
	}
	// A negated cue often precedes a noun phrase (非全新自行车 / 不要二手台灯):
	// keep the known attribute/entity prefix as the exclusion scope.
	type prefixLex struct {
		lex map[string]string
	}
	for _, cand := range []prefixLex{{conditionLexicon}, {statusLexicon}, {gradeLexicon}, {timeLexicon}, {buildingLexicon}} {
		best := ""
		bestVal := ""
		for k, v := range cand.lex {
			if strings.HasPrefix(normalized, k) && len([]rune(k)) > len([]rune(best)) {
				best, bestVal = k, v
			}
		}
		if best != "" {
			return bestVal
		}
	}
	return normalized
}

// ClassifyIntent returns the primary intent using deterministic phrase rules.
func ClassifyIntent(normalized string) string {
	for _, group := range intentLexicon {
		for _, phrase := range group.phrases {
			if containsIntentCue(normalized, phrase) {
				return group.intent
			}
		}
	}
	return IntentOther
}

// containsIntentCue avoids matching 怎么 inside 怎么样 (a discussion cue).
func containsIntentCue(normalized, phrase string) bool {
	if phrase == "怎么" {
		for offset := 0; ; {
			idx := strings.Index(normalized[offset:], phrase)
			if idx < 0 {
				return false
			}
			pos := offset + idx + len(phrase)
			if pos >= len(normalized) || !strings.HasPrefix(normalized[pos:], "样") {
				return true
			}
			offset = pos
		}
	}
	return strings.Contains(normalized, phrase)
}

func parseChineseDigit(r rune) int {
	switch r {
	case '零', '〇':
		return 0
	case '一':
		return 1
	case '二', '两':
		return 2
	case '三':
		return 3
	case '四':
		return 4
	case '五':
		return 5
	case '六':
		return 6
	case '七':
		return 7
	case '八':
		return 8
	case '九':
		return 9
	}
	return -1
}

// parseChineseNumber converts small Chinese numerals (up to 9999) to Arabic
// digits without decimals; returns "" if the input contains non-numeral text.
func parseChineseNumber(s string) string {
	if s == "" {
		return ""
	}
	if v, err := strconv.Atoi(s); err == nil {
		return strconv.Itoa(v)
	}
	total, section, number := 0, 0, 0
	seen := false
	for _, r := range s {
		if d := parseChineseDigit(r); d >= 0 {
			number = d
			seen = true
			continue
		}
		switch r {
		case '十':
			if number == 0 {
				number = 1
			}
			section += number * 10
			number = 0
			seen = true
		case '百':
			if number == 0 {
				number = 1
			}
			section += number * 100
			number = 0
			seen = true
		case '千':
			if number == 0 {
				number = 1
			}
			section += number * 1000
			number = 0
			seen = true
		case '万':
			if number == 0 && section == 0 {
				section = 1
			}
			total += (section + number) * 10000
			section, number = 0, 0
			seen = true
		default:
			return ""
		}
	}
	if !seen {
		return ""
	}
	return strconv.Itoa(total + section + number)
}

func parseChineseMoney(s string) (float64, bool) {
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return v, true
	}
	// Handle numerals ending with 半/多? Keep conservative: plain numeral only.
	digits := parseChineseNumber(s)
	if digits == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(digits, 64)
	return v, err == nil
}

func chineseDigit(s string) string {
	switch s {
	case "1":
		return "一"
	case "2":
		return "二"
	case "3":
		return "三"
	case "4":
		return "四"
	case "5":
		return "五"
	case "6":
		return "六"
	case "7":
		return "七"
	case "8":
		return "八"
	case "9":
		return "九"
	}
	return s
}

func formatMoney(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

type lexiconHit struct {
	raw string
	pos int
}

// scanLexiconLongest scans a lexicon non-overlapping longest-first; it is
// used for grade extraction where no canonical transform is needed.
func scanLexiconLongest(normalized string, lex map[string]string, _ []string) []lexiconHit {
	runes := []rune(normalized)
	used := make([]bool, len(runes))
	terms := make([]string, 0, len(lex))
	for k := range lex {
		terms = append(terms, k)
	}
	sort.SliceStable(terms, func(i, j int) bool {
		if utf8.RuneCountInString(terms[i]) != utf8.RuneCountInString(terms[j]) {
			return utf8.RuneCountInString(terms[i]) > utf8.RuneCountInString(terms[j])
		}
		return terms[i] < terms[j]
	})
	out := make([]lexiconHit, 0, 2)
	for pos := 0; pos < len(runes); {
		matched, matchedLen := "", 0
		for _, term := range terms {
			l := utf8.RuneCountInString(term)
			if l == 0 || pos+l > len(runes) {
				continue
			}
			if string(runes[pos:pos+l]) == term && !anyTrue(used[pos:pos+l]) {
				matched, matchedLen = term, l
				break
			}
		}
		if matched == "" {
			pos++
			continue
		}
		for i := pos; i < pos+matchedLen; i++ {
			used[i] = true
		}
		out = append(out, lexiconHit{raw: matched, pos: pos})
		pos += matchedLen
	}
	return out
}

func anyTrue(b []bool) bool {
	for _, v := range b {
		if v {
			return true
		}
	}
	return false
}

// StatusTagsFromText extracts canonical status markers from document text for
// ranking and rerank features.
func longestLexiconValues(normalized string, lex map[string]string) []string {
	runes := []rune(normalized)
	terms := make([]string, 0, len(lex))
	for k := range lex {
		terms = append(terms, k)
	}
	sort.SliceStable(terms, func(i, j int) bool {
		if utf8.RuneCountInString(terms[i]) != utf8.RuneCountInString(terms[j]) {
			return utf8.RuneCountInString(terms[i]) > utf8.RuneCountInString(terms[j])
		}
		return terms[i] < terms[j]
	})
	used := make([]bool, len(runes))
	out := make([]string, 0, 2)
	for pos := 0; pos < len(runes); {
		matched, matchedLen := "", 0
		for _, term := range terms {
			l := utf8.RuneCountInString(term)
			if l == 0 || pos+l > len(runes) {
				continue
			}
			if string(runes[pos:pos+l]) == term && !anyTrue(used[pos:pos+l]) {
				matched, matchedLen = term, l
				break
			}
		}
		if matched == "" {
			pos++
			continue
		}
		for i := pos; i < pos+matchedLen; i++ {
			used[i] = true
		}
		out = appendUniqueString(out, lex[matched])
		pos += matchedLen
	}
	return out
}

func StatusTagsFromText(text string) []string {
	out := longestLexiconValues(normalizePhase2(text), statusLexicon)
	sort.Strings(out)
	return out
}

// ConditionsFromText extracts condition markers from document text.
func ConditionsFromText(text string) []string {
	out := longestLexiconValues(normalizePhase2(text), conditionLexicon)
	sort.Strings(out)
	return out
}

// PriceFromText extracts a numeric price mentioned in a document body for
// rerank constraint matching. It returns 0 when no currency amount exists.
func PriceFromText(text string) (float64, bool) {
	norm := normalizePhase2(text)
	matches := rePriceSingle.FindAllStringSubmatch(norm, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= 0 {
			return v, true
		}
	}
	return 0, false
}

// CourseCodesFromText extracts canonical course codes from document text.
func CourseCodesFromText(text string) []string {
	norm := normalizePhase2(text)
	out := make([]string, 0, 2)
	for _, loc := range reCourseCode.FindAllStringSubmatch(norm, -1) {
		if len(loc) >= 2 {
			out = appendUniqueString(out, strings.ToUpper(strings.ReplaceAll(loc[1], "-", "")))
		}
	}
	sort.Strings(out)
	return out
}

var _ = fmt.Sprintf
