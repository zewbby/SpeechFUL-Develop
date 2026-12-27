package searchrelevance

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// DefaultDictionaryVersion identifies the immutable built-in campus dictionary
// compiled into the binary. Published database entries merge with this version
// and produce a new effective version (for example db-v3).
const DefaultDictionaryVersion = "builtin-v1"

// DictionaryEntry is one maintained campus term with aliases, pinyin,
// initials, course code and category. The admin/maintenance entry stores and
// versions the same shape; built-in entries are read-only defaults.
type DictionaryEntry struct {
	ID         string   `json:"id"`
	Standard   string   `json:"standard"`
	Aliases    []string `json:"aliases,omitempty"`
	Pinyin     []string `json:"pinyin,omitempty"`
	Initials   []string `json:"initials,omitempty"`
	CourseCode string   `json:"courseCode,omitempty"`
	Category   string   `json:"category,omitempty"`
	Enabled    bool     `json:"enabled"`
	Version    int64    `json:"version,omitempty"`
}

// Dictionary is an immutable, versioned query-time snapshot.
type Dictionary struct {
	Version string
	Digest  string
	Entries []DictionaryEntry
	byTerm  map[string]int
	byPy    map[string]int
	byInit  map[string]int
	// pinyinKeys are full-pinyin strings of length >=2 sorted longest first
	// for bounded compact segmentation of no-space pinyin queries.
	pinyinKeys []dictionaryPinyinKey
}

type dictionaryPinyinKey struct {
	key  string
	idx  int
	full bool
}

var builtinDictionaryEntries = []DictionaryEntry{
	{ID: "math", Standard: "高等数学", Aliases: []string{"高数", "微积分", "高数教材"}, CourseCode: "MATH101", Category: "学习"},
	{ID: "physics", Standard: "大学物理", Aliases: []string{"大物", "大学物理实验"}, CourseCode: "PHYS101", Category: "学习"},
	{ID: "english", Standard: "大学英语", Aliases: []string{"大英", "英语", "四级", "六级", "CET4", "CET6", "四六级"}, CourseCode: "ENGL101", Category: "学习"},
	{ID: "kaoyan", Standard: "考研", Aliases: []string{"研究生考试", "考研资料", "读研"}, Category: "学习"},
	{ID: "kaoyan_english", Standard: "考研英语", Aliases: []string{"考研词汇", "英语词汇"}, Category: "学习"},
	{ID: "second_hand", Standard: "二手", Aliases: []string{"闲置", "旧物", "二手交易"}, Category: "二手"},
	{ID: "bike", Standard: "自行车", Aliases: []string{"单车", "脚踏车", "山地车"}, Category: "二手"},
	{ID: "desk_lamp", Standard: "台灯", Aliases: []string{"护眼灯", "照明灯", "宿舍灯"}, Category: "二手"},
	{ID: "fan", Standard: "电风扇", Aliases: []string{"电扇", "风扇", "小风扇"}, Category: "二手"},
	{ID: "dorm", Standard: "宿舍", Aliases: []string{"寝室", "宿管"}, Category: "校园"},
	{ID: "library", Standard: "图书馆", Aliases: []string{"阅览室", "自习室"}, Category: "校园"},
	{ID: "canteen", Standard: "食堂", Aliases: []string{"餐厅", "饭堂"}, Category: "校园"},
	{ID: "campus_card", Standard: "校园卡", Aliases: []string{"一卡通", "饭卡", "学生卡"}, Category: "校园"},
	{ID: "lost_found", Standard: "失物招领", Aliases: []string{"招领", "寻物", "认领", "遗失"}, Category: "校园"},
	{ID: "carpool", Standard: "拼车", Aliases: []string{"顺风车", "搭车", "拼个车", "一起回家"}, Category: "出行"},
	{ID: "team", Standard: "组队", Aliases: []string{"约球", "搭子", "三缺一", "找人一起"}, Category: "活动"},
	{ID: "buy", Standard: "求购", Aliases: []string{"收购", "想买", "求收"}, Category: "意图"},
	{ID: "sell", Standard: "出售", Aliases: []string{"转让", "转手", "闲置出", "低价出", "卖出"}, Category: "意图"},
	{ID: "group_buy", Standard: "拼单", Aliases: []string{"团购", "一起买"}, Category: "二手"},
	{ID: "textbook", Standard: "教材", Aliases: []string{"课本", "书本", "教科书"}, Category: "学习"},
	{ID: "final_exam", Standard: "期末", Aliases: []string{"期末考试", "期末复习"}, Category: "学习"},
	{ID: "review", Standard: "复习", Aliases: []string{"复习资料", "重点笔记", "备考"}, Category: "学习"},
	{ID: "occupy_seat", Standard: "占座", Aliases: []string{"座位", "找座"}, Category: "校园"},
	{ID: "part_time", Standard: "兼职", Aliases: []string{"家教", "打工", "临时工"}, Category: "兼职"},
	{ID: "club", Standard: "社团", Aliases: []string{"协会", "招新", "纳新"}, Category: "活动"},
	{ID: "photography", Standard: "摄影", Aliases: []string{"拍照", "摄影社"}, Category: "活动"},
	{ID: "basketball", Standard: "篮球", Aliases: []string{"打篮球", "篮球场"}, Category: "活动"},
	{ID: "badminton", Standard: "羽毛球拍", Aliases: []string{"球拍", "羽毛球"}, Category: "活动"},
	{ID: "express", Standard: "快递", Aliases: []string{"驿站", "包裹", "取件"}, Category: "校园"},
	{ID: "campus_net", Standard: "校园网", Aliases: []string{"网络", "断网", "上网"}, Category: "校园"},
	{ID: "repair", Standard: "报修", Aliases: []string{"维修", "修理", "故障"}, Category: "校园"},
	{ID: "washer", Standard: "洗衣机", Aliases: []string{"洗衣房", "甩干机"}, Category: "校园"},
	{ID: "air_conditioner", Standard: "空调", Aliases: []string{"冷气", "制冷"}, Pinyin: []string{"kongtiao"}, Category: "二手"},
	{ID: "storage_box", Standard: "收纳箱", Aliases: []string{"整理箱", "收纳盒"}, Category: "二手"},
	{ID: "print", Standard: "打印", Aliases: []string{"打印店", "复印"}, Category: "校园"},
	{ID: "id_photo", Standard: "证件照", Aliases: []string{"一寸照", "照片"}, Category: "校园"},
	{ID: "exam", Standard: "考试", Aliases: []string{"期末考", "期中考试", "考试周"}, Category: "学习"},
	{ID: "signup", Standard: "报名", Aliases: []string{"报考", "注册报名"}, Category: "校园"},
	{ID: "course", Standard: "课程", Aliases: []string{"选修课", "必修课"}, Category: "学习"},
	{ID: "dorm_building", Standard: "宿舍楼", Aliases: []string{"寝室楼", "公寓"}, Category: "校园"},
	{ID: "east", Standard: "东区", Aliases: []string{"东校区"}, Category: "校园"},
	{ID: "west", Standard: "西区", Aliases: []string{"西校区"}, Category: "校园"},
	{ID: "south", Standard: "南区", Aliases: []string{"南校区"}, Category: "校园"},
	{ID: "north", Standard: "北区", Aliases: []string{"北校区"}, Category: "校园"},
	{ID: "brand_new", Standard: "全新", Aliases: []string{"未拆封", "全新未拆封"}, Category: "成色"},
	{ID: "like_new", Standard: "九成新", Aliases: []string{"九九新", "九五新"}, Category: "成色"},
	{ID: "used_good", Standard: "八成新", Aliases: []string{"七成新"}, Category: "成色"},
	{ID: "sold", Standard: "已售", Aliases: []string{"已出", "售出", "已卖", "已转让"}, Category: "状态"},
	{ID: "resolved", Standard: "已解决", Aliases: []string{"已完成", "已找到", "已领"}, Category: "状态"},
	{ID: "on_sale", Standard: "在售", Aliases: []string{"待售", "未售"}, Category: "状态"},
	{ID: "help", Standard: "求助", Aliases: []string{"怎么办", "如何", "请问", "有没有人知道"}, Category: "意图"},
	{ID: "recommend", Standard: "推荐", Aliases: []string{"测评", "评价", "怎么样", "值得买吗"}, Category: "意图"},
	{ID: "discussion", Standard: "讨论", Aliases: []string{"分享", "经验", "避雷", "安利"}, Category: "意图"},
	{ID: "recycle", Standard: "回收", Aliases: []string{"旧书回收", "课本回收"}, Category: "二手"},
	{ID: "materials", Standard: "资料", Aliases: []string{"学习资料", "笔记", "试卷", "真题"}, Category: "学习"},
	{ID: "study", Standard: "自习", Aliases: []string{"学习", "复习备考"}, Category: "学习"},
	{ID: "seat", Standard: "占座", Aliases: []string{"教室座位", "位置"}, Category: "校园"},
	{ID: "takeout", Standard: "外卖", Aliases: []string{"跑腿", "代拿"}, Category: "校园"},
	{ID: "ticket", Standard: "门票", Aliases: []string{"演出票", "电影票"}, Category: "活动"},
	{ID: "phone", Standard: "手机", Aliases: []string{"电脑", "平板", "耳机"}, Category: "二手"},
	{ID: "computer", Standard: "计算机", Aliases: []string{"电脑", "二级", "计算机二级"}, Category: "学习"},
	{ID: "school", Standard: "学校", Aliases: []string{"校内", "校门口", "北门", "南门"}, Category: "校园"},
}

func normalizeEntry(e DictionaryEntry) DictionaryEntry {
	e.ID = strings.ToLower(strings.TrimSpace(e.ID))
	e.Standard = NormalizeText(SimplifyChinese(e.Standard))
	e.CourseCode = strings.ToUpper(strings.TrimSpace(e.CourseCode))
	e.Category = strings.TrimSpace(e.Category)
	outAliases := make([]string, 0, len(e.Aliases))
	seenAlias := map[string]bool{}
	for _, a := range e.Aliases {
		n := NormalizeText(SimplifyChinese(a))
		if n == "" || n == e.Standard || seenAlias[n] {
			continue
		}
		seenAlias[n] = true
		outAliases = append(outAliases, n)
	}
	e.Aliases = outAliases
	// Pinyin and initials are derived deterministically from terms, plus any
	// explicitly maintained pronunciation overrides (for polyphonic words
	// such as 空调 kongtiao vs the default single-character reading).
	pySet := map[string]bool{}
	initSet := map[string]bool{}
	for _, p := range e.Pinyin {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			pySet[p] = true
		}
	}
	for _, p := range e.Initials {
		if p = strings.ToLower(strings.TrimSpace(p)); len(p) >= 2 {
			initSet[p] = true
		}
	}
	if e.Standard != "" {
		for _, term := range append([]string{e.Standard}, e.Aliases...) {
			if py := PinyinFull(term); py != "" {
				pySet[py] = true
			}
			if init := PinyinInitials(term); len(init) >= 2 {
				initSet[init] = true
			}
		}
		out := make([]string, 0, len(pySet))
		for k := range pySet {
			out = append(out, k)
		}
		sort.Strings(out)
		e.Pinyin = out
		inits := make([]string, 0, len(initSet))
		for k := range initSet {
			inits = append(inits, k)
		}
		sort.Strings(inits)
		e.Initials = inits
	}
	return e
}

// BuildDictionary merges enabled database entries over the built-in defaults
// and returns a deterministic snapshot. Version communicates whether custom
// entries are active (for example "builtin-v1" or "db-3").
func BuildDictionary(version string, custom []DictionaryEntry) *Dictionary {
	byID := make(map[string]DictionaryEntry, len(builtinDictionaryEntries)+len(custom))
	order := make([]string, 0, len(builtinDictionaryEntries)+len(custom))
	for _, raw := range builtinDictionaryEntries {
		e := normalizeEntry(raw)
		e.Enabled = true
		if e.ID == "" {
			continue
		}
		byID[e.ID] = e
		order = append(order, e.ID)
	}
	customVersion := int64(0)
	for _, raw := range custom {
		e := normalizeEntry(raw)
		if e.ID == "" {
			continue
		}
		if raw.Version > customVersion {
			customVersion = raw.Version
		}
		if !e.Enabled {
			// A disabled maintained entry can hide a built-in entry.
			if _, exists := byID[e.ID]; exists {
				delete(byID, e.ID)
			}
			continue
		}
		if e.Standard == "" {
			continue
		}
		if _, exists := byID[e.ID]; !exists {
			order = append(order, e.ID)
		}
		byID[e.ID] = e
	}
	entries := make([]DictionaryEntry, 0, len(byID))
	for _, id := range order {
		if e, ok := byID[id]; ok {
			entries = append(entries, e)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	if len(custom) > 0 {
		if version == "" || version == DefaultDictionaryVersion {
			version = fmt.Sprintf("db-%d", customVersion)
		}
	} else if version == "" {
		version = DefaultDictionaryVersion
	}
	d := &Dictionary{
		Version: version, Entries: entries,
		byTerm: make(map[string]int), byPy: make(map[string]int), byInit: make(map[string]int),
	}
	h := sha256.New()
	for i, e := range entries {
		_, _ = fmt.Fprintf(h, "%s\x1f%s\x1f%s\x1f%s\x1f%s\x1f%v\n", e.ID, e.Standard, strings.Join(e.Aliases, ","), e.CourseCode, e.Category, e.Enabled)
		for _, term := range append([]string{e.Standard}, e.Aliases...) {
			// Prefer the first enabled entry in sorted order for duplicate terms.
			if _, ok := d.byTerm[term]; !ok {
				d.byTerm[term] = i
			}
		}
		for _, py := range e.Pinyin {
			if _, ok := d.byPy[py]; !ok {
				d.byPy[py] = i
			}
			if len(py) >= 2 {
				d.pinyinKeys = append(d.pinyinKeys, dictionaryPinyinKey{key: py, idx: i, full: true})
			}
		}
		for _, in := range e.Initials {
			if len(in) >= 2 {
				if _, ok := d.byInit[in]; !ok {
					d.byInit[in] = i
				}
				d.pinyinKeys = append(d.pinyinKeys, dictionaryPinyinKey{key: in, idx: i, full: false})
			}
		}
	}
	d.Digest = hex.EncodeToString(h.Sum(nil))[:16]
	sort.SliceStable(d.pinyinKeys, func(i, j int) bool {
		if len(d.pinyinKeys[i].key) != len(d.pinyinKeys[j].key) {
			return len(d.pinyinKeys[i].key) > len(d.pinyinKeys[j].key)
		}
		if d.pinyinKeys[i].key != d.pinyinKeys[j].key {
			return d.pinyinKeys[i].key < d.pinyinKeys[j].key
		}
		return d.pinyinKeys[i].idx < d.pinyinKeys[j].idx
	})
	return d
}

// DefaultDictionary returns the built-in snapshot.
func DefaultDictionary() *Dictionary { return BuildDictionary(DefaultDictionaryVersion, nil) }

// DictionaryVersion returns a safe version label even on a nil receiver.
func (d *Dictionary) dictionaryVersion() string {
	if d == nil || d.Version == "" {
		return DefaultDictionaryVersion
	}
	return d.Version
}

// DictionaryDigest returns a stable digest even on a nil dictionary.
func (d *Dictionary) dictionaryDigest() string {
	if d == nil || d.Digest == "" {
		return "builtin-v1-default"
	}
	return d.Digest
}

// Entry returns the entry for a standard term/alias after phase-two
// normalization. It is used by tests and admin tooling.
func (d *Dictionary) Entry(term string) (DictionaryEntry, bool) {
	if d == nil {
		d = DefaultDictionary()
	}
	norm := NormalizeText(SimplifyChinese(term))
	i, ok := d.byTerm[norm]
	if !ok {
		return DictionaryEntry{}, false
	}
	return d.Entries[i], true
}

// Match is one longest-match hit in the query.
type Match struct {
	Term    string
	Entry   DictionaryEntry
	Start   int
	End     int
	IsAlias bool
}

// DictionaryMatch finds non-overlapping longest dictionary matches in the
// normalized query. Expansion is intentionally bounded: callers receive at
// most maxMatches matches and at most maxExpansions extra terms.
func (d *Dictionary) DictionaryMatch(normalized string, maxMatches int) []Match {
	if d == nil {
		d = DefaultDictionary()
	}
	if maxMatches <= 0 {
		maxMatches = 8
	}
	runes := []rune(normalized)
	out := make([]Match, 0, maxMatches)
	for pos := 0; pos < len(runes); {
		bestLen := 0
		var best DictionaryEntry
		bestIsAlias := false
		// Try longest prefix up to 12 runes; dictionary terms are bounded.
		for l := minInt(12, len(runes)-pos); l >= 1; l-- {
			term := string(runes[pos : pos+l])
			if idx, ok := d.byTerm[term]; ok {
				e := d.Entries[idx]
				if e.Enabled {
					bestLen = l
					best = e
					bestIsAlias = e.Standard != term
					break
				}
			}
			if l == 1 {
				// Single Chinese characters are not expanded: too broad and
				// would create unbounded synonym noise.
				break
			}
		}
		if bestLen == 0 {
			pos++
			continue
		}
		term := string(runes[pos : pos+bestLen])
		out = append(out, Match{Term: term, Entry: best, Start: pos, End: pos + bestLen, IsAlias: bestIsAlias})
		pos += bestLen
		if len(out) >= maxMatches {
			break
		}
	}
	return out
}

// Expansions returns bounded extra terms (standards, aliases, course codes)
// for the matched dictionary entries, excluding terms already present in the
// query. Deterministic order: matches in query order, standard before aliases.
func (d *Dictionary) Expansions(normalized string, matches []Match, max int) []string {
	if max <= 0 {
		max = 4
	}
	seen := map[string]bool{}
	for _, m := range matches {
		seen[m.Term] = true
	}
	out := make([]string, 0, max)
	add := func(term string) {
		if len(out) >= max || term == "" || seen[term] {
			return
		}
		seen[term] = true
		out = append(out, term)
	}
	for _, m := range matches {
		e := m.Entry
		add(e.Standard)
		for _, a := range e.Aliases {
			add(a)
		}
		if e.CourseCode != "" {
			add(strings.ToLower(e.CourseCode))
		}
	}
	return out
}

// PinyinMatch represents a pinyin query resolved to dictionary entries.
type PinyinMatch struct {
	Token   string
	Entry   DictionaryEntry
	Initial bool
}

// MatchPinyin resolves an ASCII pinyin query against dictionary full-pinyin
// and initials keys. Tokens are matched whole, then a compact no-space form
// may be segmented into known full pinyin segments (length >= 2). Expansion
// is bounded by maxEntries.
func (d *Dictionary) MatchPinyin(query string, maxEntries int) []PinyinMatch {
	if d == nil {
		d = DefaultDictionary()
	}
	if maxEntries <= 0 {
		maxEntries = 4
	}
	if !IsASCIILetters(query) {
		return nil
	}
	lower := strings.ToLower(strings.TrimSpace(query))
	tokens := strings.FieldsFunc(lower, func(r rune) bool { return !(r >= 'a' && r <= 'z') })
	out := make([]PinyinMatch, 0, maxEntries)
	seen := map[int]bool{}
	for _, tok := range tokens {
		if len(tok) < 2 {
			continue
		}
		if idx, ok := d.byPy[tok]; ok && !seen[idx] {
			seen[idx] = true
			out = append(out, PinyinMatch{Token: tok, Entry: d.Entries[idx]})
			if len(out) >= maxEntries {
				return out
			}
			continue
		}
		if idx, ok := d.byInit[tok]; ok && !seen[idx] {
			seen[idx] = true
			out = append(out, PinyinMatch{Token: tok, Entry: d.Entries[idx], Initial: true})
			if len(out) >= maxEntries {
				return out
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	// No whole token matched: attempt bounded segmentation of the compact
	// query over known full-pinyin keys (never single-letter initials).
	compact := strings.Join(tokens, "")
	if len(compact) < 4 {
		return nil
	}
	// Dynamic programming over compact string; store one deterministic split.
	n := len(compact)
	from := make([]int, n+1)
	for i := range from {
		from[i] = -1
	}
	type step struct {
		prev int
		idx  int
	}
	steps := make([]step, n+1)
	for i := range steps {
		steps[i] = step{prev: -1, idx: -1}
	}
	from[0] = 0
	for i := 0; i < n; i++ {
		if from[i] < 0 {
			continue
		}
		for _, pk := range d.pinyinKeys {
			if !pk.full || len(pk.key) < 2 {
				continue
			}
			if len(out) >= maxEntries {
				break
			}
			if strings.HasPrefix(compact[i:], pk.key) {
				j := i + len(pk.key)
				if j == n || from[j] < 0 {
					if from[j] < 0 {
						from[j] = i
						steps[j] = step{prev: i, idx: pk.idx}
					}
				}
			}
		}
	}
	if from[n] < 0 {
		return nil
	}
	for pos := n; pos > 0; {
		st := steps[pos]
		if st.idx >= 0 && !seen[st.idx] {
			seen[st.idx] = true
			out = append(out, PinyinMatch{Token: compact[st.prev:pos], Entry: d.Entries[st.idx]})
		}
		pos = st.prev
		if len(out) >= maxEntries {
			break
		}
	}
	// Restore left-to-right order for deterministic suggestions.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func isKnownNonDictionaryTerm(term string) bool {
	for _, lex := range []map[string]string{timeLexicon, gradeLexicon, semesterLexicon, buildingLexicon, conditionLexicon, statusLexicon} {
		if _, ok := lex[term]; ok {
			return true
		}
	}
	return false
}

// TypoSuggestion finds a dictionary term within edit distance 1 of an
// unmatched CJK query fragment (length >= 2; short tokens are not expanded).
func (d *Dictionary) TypoSuggestion(normalized string, matched []Match, max int) []string {
	if d == nil {
		d = DefaultDictionary()
	}
	if max <= 0 {
		max = 2
	}
	matchedRunes := make([]bool, len([]rune(normalized)))
	runes := []rune(normalized)
	for _, m := range matched {
		for i := m.Start; i < m.End && i < len(matchedRunes); i++ {
			matchedRunes[i] = true
		}
	}
	// Collect contiguous unmatched Han runs of length 2-6. Long runs are
	// natural language and are not typo-corrected; short runs may also try
	// 2-3 rune windows to isolate a single typo word in a short phrase.
	candidates := make([]string, 0, 8)
	appendWindow := func(w string) {
		n := utf8.RuneCountInString(w)
		if n < 2 || n > 6 {
			return
		}
		for _, c := range candidates {
			if c == w {
				return
			}
		}
		if len(candidates) < 16 {
			candidates = append(candidates, w)
		}
	}
	for i := 0; i < len(runes); {
		if matchedRunes[i] || !isHanRune(runes[i]) {
			i++
			continue
		}
		j := i
		for j < len(runes) && !matchedRunes[j] && isHanRune(runes[j]) {
			j++
		}
		run := string(runes[i:j])
		runLen := j - i
		// Only the whole unmatched short run is considered: sliding windows
		// over natural 4-character phrases created false typo suggestions.
		if runLen >= 2 && runLen <= 6 {
			appendWindow(run)
		}
		i = j
	}
	type typoCandidate struct {
		term  string
		score int
	}
	outCandidates := make([]typoCandidate, 0, 6)
	for _, cand := range candidates {
		if _, ok := d.byTerm[cand]; ok {
			continue
		}
		// Do not "correct" a legitimate structured term that is simply not part
		// of the campus dictionary (for example 周末 -> 期末 was a false typo).
		if isKnownNonDictionaryTerm(cand) {
			continue
		}
		candPy := PinyinFull(cand)
		for _, e := range d.Entries {
			if !e.Enabled {
				continue
			}
			best := ""
			bestScore := 1 << 30
			for _, term := range append([]string{e.Standard}, e.Aliases...) {
				candLen, termLen := utf8.RuneCountInString(cand), utf8.RuneCountInString(term)
				if termLen < 2 || absInt(termLen-candLen) > 1 || (candLen < 3 && termLen != candLen) {
					continue
				}
				ed := levenshtein(cand, term)
				if ed > 1 {
					continue
				}
				// Tie-break homophone/typo ambiguity with pinyin distance so a
				// one-character typo prefers the homophonic standard term.
				pyDist := levenshtein(candPy, PinyinFull(term))
				if ed == 1 && pyDist > 1 {
					continue
				}
				score := ed*10 + pyDist
				if score < bestScore {
					bestScore = score
					best = term
				}
			}
			if best != "" && best != normalized {
				outCandidates = append(outCandidates, typoCandidate{term: best, score: bestScore})
			}
		}
	}
	sort.SliceStable(outCandidates, func(i, j int) bool {
		if outCandidates[i].score != outCandidates[j].score {
			return outCandidates[i].score < outCandidates[j].score
		}
		if utf8.RuneCountInString(outCandidates[i].term) != utf8.RuneCountInString(outCandidates[j].term) {
			return utf8.RuneCountInString(outCandidates[i].term) > utf8.RuneCountInString(outCandidates[j].term)
		}
		return outCandidates[i].term < outCandidates[j].term
	})
	out := make([]string, 0, max)
	seen := map[string]bool{}
	for _, tc := range outCandidates {
		if seen[tc.term] {
			continue
		}
		seen[tc.term] = true
		out = append(out, tc.term)
		if len(out) >= max {
			break
		}
	}
	return out
}

func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			v := prev[j] + 1
			if cur[j-1]+1 < v {
				v = cur[j-1] + 1
			}
			if prev[j-1]+cost < v {
				v = prev[j-1] + cost
			}
			cur[j] = v
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

func isHanRune(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF }

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// editDistanceAtMost reports Levenshtein distance <= max without allocating.
func editDistanceAtMost(a, b string, max int) bool {
	ar, br := []rune(a), []rune(b)
	if absInt(len(ar)-len(br)) > max {
		return false
	}
	if len(ar) == 0 || len(br) == 0 {
		return len(ar) <= max && len(br) <= max
	}
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			v := prev[j] + 1
			if cur[j-1]+1 < v {
				v = cur[j-1] + 1
			}
			if prev[j-1]+cost < v {
				v = prev[j-1] + cost
			}
			cur[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > max {
			return false
		}
		prev, cur = cur, prev
	}
	return prev[len(br)] <= max
}

// DictDigestForVersion returns a compact digest used in cursor bindings.
func (d *Dictionary) DictDigestForVersion() string {
	if d == nil {
		return ""
	}
	return d.Version + ":" + d.dictionaryDigest()
}
