// search-eval-phase2-gen deterministically writes the fixed phase-two
// synthetic corpus and query/qrels assets. It must not modify the phase-one
// search-eval assets. Calibration and holdout queries are checked to be
// text-disjoint after normalization.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type p2Topic struct {
	key       string
	title     string
	body      string
	tags      []string
	pinyin    string
	typo      string
	basePrice int
}

var p2Topics = []p2Topic{
	{"bike", "校园自行车转让", "校内可自提，骑行舒适", []string{"二手", "自行车"}, "zixingche", "自行陈", 80},
	{"lamp", "宿舍护眼台灯", "三档调光，亮度充足", []string{"宿舍", "台灯"}, "sushe taideng", "台登", 30},
	{"fan", "静音电风扇", "宿舍小风扇，夏天必备", []string{"电扇", "宿舍"}, "dianfengshan", "电风散", 40},
	{"textbook", "大学教材课本", "公共课课本，笔记齐全", []string{"教材", "学习"}, "daxue jiaocai", "教才", 20},
	{"math", "高等数学复习资料", "高数重点笔记与往年试卷", []string{"高数", "复习"}, "gaoshu fuxi", "高等数雪", 25},
	{"kaoyan", "考研英语单词书", "考研英语核心词汇与真题", []string{"考研", "英语"}, "kaoyan yingyu", "考研英雨", 35},
	{"card", "校园卡一卡通", "食堂消费与门禁通用", []string{"校园卡", "一卡通"}, "xiaoyuanka", "校园咔", 10},
	{"carpool", "周末拼车回家", "周五下午学校北门出发", []string{"拼车", "出行"}, "pinche huijia", "拼扯", 20},
	{"basketball", "篮球约球组队", "周末操场三缺一", []string{"篮球", "组队"}, "lanqiu zudui", "篮求", 5},
	{"badminton", "羽毛球拍两支", "手胶齐全，适合拼单", []string{"羽毛球", "拼单"}, "yumaoqiupai", "羽毛球柏", 60},
	{"box", "宿舍折叠收纳箱", "寝室整理衣物杂物", []string{"收纳", "宿舍"}, "shounaxiang", "收纳相", 15},
	{"washer", "寝室洗衣机", "小型全自动，省水省电", []string{"洗衣机", "宿舍"}, "xiyiji", "洗衣几", 300},
	{"aircon", "宿舍空调", "冷暖两用，遥控齐全", []string{"空调", "宿舍"}, "kongtiao", "空条", 500},
	{"campusnet", "校园网报修", "宿舍网络故障排查", []string{"校园网", "报修"}, "xiaoyuanwang", "校园忘", 0},
	{"express", "校园快递代取", "驿站包裹代拿", []string{"快递", "跑腿"}, "kuaidi", "快弟", 3},
	{"parttime", "周末兼职家教", "小学家教，有耐心", []string{"兼职", "家教"}, "jianzhi jiajiao", "兼植", 50},
	{"photo", "摄影社团招新", "欢迎喜欢拍照的同学", []string{"摄影", "社团"}, "sheying zhaoxin", "摄形", 0},
	{"club", "社团纳新", "兴趣社团招新欢迎加入", []string{"社团", "招新"}, "shetuan naxin", "社图", 0},
	{"exam", "期末考试复习", "考试周复习安排与资料", []string{"考试", "复习"}, "qimo kaoshi", "考式", 10},
	{"print", "打印复印证件照", "校内打印店便宜复印", []string{"打印", "证件照"}, "dayin fuyin", "打映", 5},
}

type variantSpec struct {
	condition string
	building  string
	short     string
	grade     string
	semester  string
	priceAdd  int
}

var variantSpecs = []variantSpec{
	{"全新", "图书馆", "图书馆", "大一", "上学期", 0},
	{"九成新", "西区3舍", "西区3舍", "大二", "下学期", 20},
	{"八成新", "食堂", "食堂", "大三", "上学期", 40},
	{"二手", "东区", "东区", "大四", "下学期", 60},
}

func docID(n int) string     { return fmt.Sprintf("40000000-0000-4000-8000-%012d", n) }
func channelID(n int) string { return fmt.Sprintf("30000000-0000-4000-8000-%012d", n) }

func normText(s string) string {
	return searchrelevance.NormalizePhase2Query(s)
}

func stripPrefixRunes(s, prefix string) string {
	rs, rp := []rune(s), []rune(prefix)
	if len(rs) >= len(rp) && string(rs[:len(rp)]) == prefix {
		return string(rs[len(rp):])
	}
	return s
}

func main() {
	dir := flag.String("out", "testdata/search-eval-phase2", "output directory")
	flag.Parse()
	if err := os.MkdirAll(*dir, 0755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	var corpus []searchrelevance.EvalDocument
	type docMeta struct {
		topicIdx int
		variant  int
	}
	metaByID := map[string]docMeta{}
	seq := 0
	for ti, tp := range p2Topics {
		for vi, vs := range variantSpecs {
			seq++
			id := docID(seq)
			price := tp.basePrice + vs.priceAdd
			title := fmt.Sprintf("%s（%s·%s）", tp.title, vs.condition, vs.short)
			body := fmt.Sprintf("%s；成色%s，%s，%s%s，价格 %d 元，在售，编号 HN-2026-%04d。", tp.body, vs.condition, vs.building, vs.grade, vs.semester, price, 1000+seq)
			pub := base.Add(time.Duration(ti*3+vi*2) * 24 * time.Hour)
			corpus = append(corpus, searchrelevance.EvalDocument{
				PostID: id, ChannelID: channelID((ti + vi) % 6), Title: title, Body: body,
				Tags: tp.tags, AuthorID: fmt.Sprintf("author-%02d-%d", ti+1, vi+1),
				PublishedAt: pub, Ordinal: int64(seq),
			})
			metaByID[id] = docMeta{ti, vi}
		}
	}
	// Dedicated closed-status distractors (已售/已解决/已过期).
	closedTitles := []string{
		"已售出的护眼台灯", "已解决的校园卡寻物", "已过期的周末拼车信息",
		"已售出的校园自行车", "已解决的失物招领", "已过期的活动门票",
	}
	closedBodies := []string{
		"台灯已售出，请勿再联系", "校园卡已解决，失主已认领", "拼车信息已过期，请勿联系",
		"自行车已售出，感谢关注", "失物招领已解决", "活动已过期，门票作废",
	}
	closedIDs := make([]string, 0, len(closedTitles))
	for i, title := range closedTitles {
		seq++
		id := docID(seq)
		corpus = append(corpus, searchrelevance.EvalDocument{
			PostID: id, ChannelID: channelID(0), Title: title, Body: closedBodies[i],
			Tags: []string{"二手", "状态"}, AuthorID: fmt.Sprintf("closed-author-%d", i+1),
			PublishedAt: base.Add(time.Duration(30+i) * 24 * time.Hour), Ordinal: int64(seq),
		})
		closedIDs = append(closedIDs, id)
	}
	// Template/author-concentration cluster for diversity checks.
	templateIDs := make([]string, 0, 6)
	for i := 1; i <= 6; i++ {
		seq++
		id := docID(seq)
		corpus = append(corpus, searchrelevance.EvalDocument{
			PostID: id, ChannelID: channelID(4),
			Title: fmt.Sprintf("高数复习资料分享 第%d期", i),
			Body:  fmt.Sprintf("高数复习资料模板内容 第%d期，编号 HN-2026-%04d。", i, 2000+seq),
			Tags:  []string{"高数", "复习"}, AuthorID: "template-author",
			PublishedAt: base.Add(time.Duration(150+i) * 24 * time.Hour), Ordinal: int64(seq),
		})
		templateIDs = append(templateIDs, id)
	}
	diversityCoreID := ""
	{
		seq++
		id := docID(seq)
		corpus = append(corpus, searchrelevance.EvalDocument{
			PostID: id, ChannelID: channelID(0),
			Title: "高数复习资料重点笔记核心整理",
			Body:  "高数复习资料：高等数学重点笔记与真题整理，重点突出，适合期末复习，推荐分享，编号 HN-2026-3001。",
			Tags:  []string{"高数", "复习"}, AuthorID: "quality-author-core",
			PublishedAt: base.Add(200 * 24 * time.Hour), Ordinal: int64(seq),
		})
		diversityCoreID = id
	}
	qualityTitles := []string{
		"高数复习资料重点笔记", "高数复习资料期末冲刺", "高数复习资料真题整理", "高数复习资料错题精选",
		"高数复习资料公式总结", "高数复习资料题库详解", "高数复习资料课堂板书", "高数复习资料专题突破",
		"高数复习资料模拟试卷", "高数复习资料考点归纳", "高数复习资料例题精讲", "高数复习资料考前押题",
	}
	qualityIDs := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		seq++
		id := docID(seq)
		corpus = append(corpus, searchrelevance.EvalDocument{
			PostID: id, ChannelID: channelID(i % 6),
			Title: qualityTitles[i],
			Body:  fmt.Sprintf("高数复习资料与高等数学重点笔记整理，%s，适合期末复习。", stripPrefixRunes(qualityTitles[i], "高数复习资料")),
			Tags:  []string{"高数", "复习"}, AuthorID: fmt.Sprintf("quality-author-%02d", i+1),
			PublishedAt: base.Add(time.Duration(120+i) * 24 * time.Hour), Ordinal: int64(seq),
		})
		qualityIDs = append(qualityIDs, id)
	}

	topicExtraDocs := map[int][]string{}
	// Negation/attribute/multi-constraint queries: target one specific variant,
	// with other variants and closed-status distractors as decoys.
	type constraintCase struct {
		text     string
		topicIdx int
		variant  int
	}
	negCal := []constraintCase{
		{"求购西区3舍台灯，不要二手，预算120元以内", 1, 1},
		{"图书馆自行车，不要已售", 0, 0},
		{"西区3舍电风扇，不要二手，预算100元以内", 2, 1},
		{"大一上学期教材，不要已售", 3, 0},
		{"西区3舍高等数学，不要二手", 4, 1},
		{"大二下学期考研英语，不要二手", 5, 1},
		{"西区3舍校园卡，不要二手，不要已售", 6, 1},
		{"图书馆拼车信息，不要二手", 7, 0},
		{"东区篮球，非全新", 8, 3},
		{"西区3舍羽毛球拍，不要二手，预算200元以内", 9, 1},
		{"图书馆收纳箱，不要八成新", 10, 0},
		{"大二下学期洗衣机，不要已解决", 11, 1},
		{"食堂空调，不要全新", 12, 2},
		{"西区3舍摄影社团招新，不要二手", 16, 1},
	}
	negHold := []constraintCase{
		{"求购图书馆台灯，不要九成新，预算80元以内", 1, 0},
		{"西区3舍自行车，不要已售", 0, 1},
		{"东区电风扇，非全新", 2, 3},
		{"大二下学期教材，不要二手", 3, 1},
		{"图书馆高等数学，不要二手", 4, 0},
		{"3舍校园卡，不要二手，不要已售，预算50元以内", 6, 1},
		{"食堂羽毛球拍，不要全新", 9, 2},
		{"东区收纳箱，不要九成新", 10, 3},
		{"图书馆考研英语，不要二手", 5, 0},
		{"东区洗衣机，不要全新", 11, 3},
	}

	negTerms := []string{"二手", "全新", "九成新", "已售", "已解决", "八成新"}
	negTermsFor := func(text string) []string {
		var out []string
		for _, t := range negTerms {
			if strings.Contains(text, "不要"+t) || strings.Contains(text, "非"+t) || (strings.Contains(text, "除") && strings.Contains(text, "外") && strings.Contains(text, t)) {
				out = append(out, t)
			}
		}
		return out
	}
	addDecoys := func(c constraintCase) {
		for _, nt := range negTermsFor(c.text) {
			tp := p2Topics[c.topicIdx]
			vs := variantSpecs[c.variant]
			seq++
			id := docID(seq)
			condition := vs.condition
			status := "在售"
			if nt == "已售" || nt == "已解决" || nt == "已过期" {
				status = nt
			} else {
				condition = nt
			}
			price := tp.basePrice + vs.priceAdd
			title := fmt.Sprintf("%s（%s·%s·%s）", tp.title, condition, vs.short, status)
			body := fmt.Sprintf("%s；成色%s，%s，%s%s，价格 %d 元，%s，编号 HN-2026-%04d。", tp.body, condition, vs.building, vs.grade, vs.semester, price, status, 1000+seq)
			corpus = append(corpus, searchrelevance.EvalDocument{
				PostID: id, ChannelID: channelID((c.topicIdx + c.variant) % 6), Title: title, Body: body,
				Tags: tp.tags, AuthorID: fmt.Sprintf("decoy-author-%02d-%s", c.topicIdx+1, nt),
				PublishedAt: base.Add(time.Duration(c.topicIdx*3+c.variant*2)*24*time.Hour - time.Hour), Ordinal: int64(seq),
			})
			topicExtraDocs[c.topicIdx] = append(topicExtraDocs[c.topicIdx], id)
		}
	}
	for _, c := range negCal {
		addDecoys(c)
	}
	for _, c := range negHold {
		addDecoys(c)
	}

	var queries []searchrelevance.EvalQuery
	var qrels []searchrelevance.EvalJudgment
	querySeen := map[string]string{}
	addQuery := func(category, split, text string, judgments map[string]int) string {
		norm := normText(text)
		if prev, ok := querySeen[norm]; ok {
			fmt.Fprintf(os.Stderr, "duplicate query text: %q collides with %s\n", text, prev)
			os.Exit(1)
		}
		qid := fmt.Sprintf("p2-%03d", len(queries)+1)
		querySeen[norm] = qid
		queries = append(queries, searchrelevance.EvalQuery{ID: qid, Text: text, Category: category, Split: split})
		judgedPosts := make([]string, 0, len(judgments))
		for post := range judgments {
			judgedPosts = append(judgedPosts, post)
		}
		sort.Strings(judgedPosts)
		for _, post := range judgedPosts {
			qrels = append(qrels, searchrelevance.EvalJudgment{QueryID: qid, PostID: post, Grade: judgments[post]})
		}
		return qid
	}
	splitFor := func(i, total int, split string) string { return split }
	_ = splitFor
	topicDoc := func(ti, vi int) string {
		return docID(ti*len(variantSpecs) + vi + 1)
	}
	topicDocs := func(ti int) map[string]int {
		out := map[string]int{}
		for vi := 0; vi < 4; vi++ {
			out[topicDoc(ti, vi)] = 3
		}
		for _, id := range topicExtraDocs[ti] {
			out[id] = 1
		}
		return out
	}
	splitByIndex := func(i int) string {
		if i < 12 {
			return "calibration"
		}
		return "holdout"
	}
	// Paraphrase / colloquial phrasing generated from topic semantics.
	paraphrases := []string{
		"闲置单车想转手", "寝室照明灯便宜出", "夏天宿舍小电扇", "公共课课本转让", "微积分重点笔记和往年试卷", "研究生入学英语词汇书", "饭卡遗失认领", "周五顺风车去车站", "找人一起打篮球", "羽毛球团购拼单", "寝室衣物整理箱", "小型全自动洗衣机", "冷暖空调转让", "宿舍网络维修", "驿站包裹代拿", "小学家教兼职", "拍照兴趣小组纳新", "兴趣协会招新", "考试周复习安排", "校内打印复印服务",
	}
	colloquials := []string{
		"出个山地车有人要吗", "宿舍台灯便宜卖有人要吗", "小风扇宿舍用谁要", "课本便宜出", "高数期末怎么复习", "考研英语资料转让", "饭卡丢了去哪里领", "周五有一起拼车的吗", "周末打篮球来人", "有没有人一起拼羽毛球拍", "宿舍收纳箱便宜卖", "寝室洗衣机好用吗", "宿舍空调有人收吗", "校园网连不上怎么办", "快递到了帮忙取一下", "周末找家教工作", "摄影社招新了", "社团招新欢迎加入", "期末复习找座位", "打印店在哪里",
	}
	for ti := 0; ti < 20; ti++ {
		split := splitByIndex(ti)
		// exact: unique title of variant 0
		addQuery("exact", split, corpusOriginTitle(corpus, topicDoc(ti, 0)), map[string]int{topicDoc(ti, 0): 3})
	}
	for ti := 0; ti < 20; ti++ {
		split := splitByIndex(ti)
		// identifier: unique HN code of variant 1
		id := topicDoc(ti, 1)
		addQuery("identifier", split, fmt.Sprintf("HN-2026-%04d", 1000+ti*4+2), map[string]int{id: 3})
	}
	for ti := 0; ti < 20; ti++ {
		split := splitByIndex(ti)
		addQuery("paraphrase", split, paraphrases[ti], topicDocs(ti))
	}
	for ti := 0; ti < 20; ti++ {
		split := splitByIndex(ti)
		addQuery("colloquial", split, colloquials[ti], topicDocs(ti))
	}
	for ti := 0; ti < 20; ti++ {
		split := splitByIndex(ti)
		tp := p2Topics[ti]
		if ti%2 == 0 {
			addQuery("typo_pinyin", split, tp.pinyin, topicDocs(ti))
		} else {
			addQuery("typo_pinyin", split, tp.typo, topicDocs(ti))
		}
	}
	for _, c := range negCal {
		addQuery("negation_attribute", "calibration", c.text, map[string]int{topicDoc(c.topicIdx, c.variant): 3})
	}
	for _, c := range negHold {
		addQuery("negation_attribute", "holdout", c.text, map[string]int{topicDoc(c.topicIdx, c.variant): 3})
	}
	garbage := []string{
		"asdfghjkl qwerty", "zzzzxxxxyyyy", "!!!???...", "1234567890abcdef", "lorem ipsum dolor", "xkcd 42", "~~~^^^&&&", "😀😀😀😀",
		"qqqwwwweee", "不存在的乱码词甲乙丙", "null null null", "0xdeadbeef", "pppppppp", "mmmmnnnn", "abcabcabcabc", "随机乱码不存在文字",
	}
	for i, g := range garbage {
		split := "calibration"
		if i >= 10 {
			split = "holdout"
		}
		addQuery("garbage", split, g, map[string]int{})
	}
	divQueries := []struct {
		text, split string
	}{
		{"高数复习资料", "calibration"},
		{"高数复习资料推荐", "calibration"},
		{"高数复习资料整理", "holdout"},
		{"高数复习资料分享", "holdout"},
	}
	for _, dq := range divQueries {
		judgments := map[string]int{diversityCoreID: 3}
		for _, qid := range qualityIDs {
			judgments[qid] = 2
		}
		for _, tid := range templateIDs {
			judgments[tid] = 1
		}
		addQuery("diversity", dq.split, dq.text, judgments)
	}

	// Enforce calibration/holdout query text disjointness after normalization.
	calTexts := map[string]string{}
	holdTexts := map[string]string{}
	for _, q := range queries {
		norm := normText(q.Text)
		if q.Split == "calibration" {
			if prev, ok := calTexts[norm]; ok {
				fmt.Fprintf(os.Stderr, "duplicate calibration query: %s/%s\n", prev, q.ID)
				os.Exit(1)
			}
			calTexts[norm] = q.ID
		} else if q.Split == "holdout" {
			if prev, ok := holdTexts[norm]; ok {
				fmt.Fprintf(os.Stderr, "duplicate holdout query: %s/%s\n", prev, q.ID)
				os.Exit(1)
			}
			holdTexts[norm] = q.ID
		} else {
			fmt.Fprintln(os.Stderr, "invalid split")
			os.Exit(1)
		}
	}
	for norm, qid := range holdTexts {
		if prev, ok := calTexts[norm]; ok {
			fmt.Fprintf(os.Stderr, "calibration/holdout overlap: %s %s %s\n", norm, prev, qid)
			os.Exit(1)
		}
	}
	_ = closedIDs
	writeJSON := func(name string, value any) []byte {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		raw = append(raw, '\n')
		if err := os.WriteFile(filepath.Join(*dir, name), raw, 0644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return raw
	}
	corpusRaw := writeJSON("corpus.json", corpus)
	queriesRaw := writeJSON("queries.json", queries)
	qrelsRaw := writeJSON("qrels.json", qrels)
	sha := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	manifest := map[string]any{
		"version":            "search-eval-phase2-v2",
		"description":        "Fixed synthetic phase-two evaluation set: structured attributes, negation, pinyin/typo, multi-constraint, garbage and diversity slices with disjoint calibration/holdout query texts",
		"source":             "Deterministic synthetic corpus and queries; no personal or production data",
		"corpusSha256":       sha(corpusRaw),
		"queriesSha256":      sha(queriesRaw),
		"qrelsSha256":        sha(qrelsRaw),
		"documentCount":      len(corpus),
		"queryCount":         len(queries),
		"calibrationQueries": len(calTexts),
		"holdoutQueries":     len(holdTexts),
	}
	writeJSON("manifest.json", manifest)
	fmt.Printf("wrote %d documents, %d queries (%d calibration, %d holdout) to %s\n", len(corpus), len(queries), len(calTexts), len(holdTexts), *dir)
}

func corpusOriginTitle(corpus []searchrelevance.EvalDocument, id string) string {
	for _, d := range corpus {
		if d.PostID == id {
			return d.Title
		}
	}
	return ""
}
