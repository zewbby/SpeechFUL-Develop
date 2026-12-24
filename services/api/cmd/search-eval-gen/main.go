// search-eval-gen deterministically writes the fixed synthetic offline
// evaluation assets (corpus, queries, qrels, manifest). It contains no personal
// or production data and must not be used to overwrite an approved dataset.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type topic struct {
	title      string
	body       string
	tags       []string
	paraphrase string
	colloquial string
	typoPinyin string
}

var topics = []topic{
	{"二手自行车转让", "九成新山地自行车，校内可自提，价格可小刀", []string{"二手", "自行车"}, "闲置单车出售", "出个自行车有人要吗", "ershou zixingche"},
	{"图书馆自习占座", "图书馆四楼靠窗位置，晚上七点后有空位", []string{"图书馆", "自习"}, "阅览室复习位置", "晚上去图书馆学习找座", "tushuguan zixi"},
	{"高等数学期末复习资料", "高数重点笔记和往年试卷整理，含极限与积分", []string{"高数", "复习"}, "微积分考试重点", "高数期末怎么复习", "gaoshu fuxi"},
	{"宿舍台灯出售", "护眼LED台灯，亮度三档，毕业清仓", []string{"宿舍", "台灯"}, "寝室照明灯便宜出", "宿舍台灯有人收吗", "sushe taideng"},
	{"校园卡丢失招领", "在食堂二楼捡到一张校园卡，请失主联系", []string{"失物招领", "校园卡"}, "饭卡遗失认领", "谁丢饭卡了来领", "xiaoyuanka zhaoling"},
	{"羽毛球拍拼单", "羽毛球拍两支配手胶，拼单更便宜", []string{"羽毛球", "拼单"}, "球拍团购一起买", "有没有人一起拼羽毛球拍", "yumaoqiu paidan"},
	{"考研英语单词书", "考研英语核心词汇书，有少量笔记", []string{"考研", "英语"}, "研究生入学考试词汇", "考研英语资料转让", "kaoyan yingyu"},
	{"周末拼车回家", "周五下午从学校北门出发，拼车到高铁站", []string{"拼车", "回家"}, "顺风车去车站", "周五有一起拼车的吗", "pinche huijia"},
	{"电风扇低价出", "宿舍小电扇，静音省电，夏天必备", []string{"电扇", "宿舍"}, "小风扇转让", "出个小风扇宿舍用", "dianfengshan"},
	{"计算机二级报名", "计算机二级考试报名时间和地点通知", []string{"计算机", "考试"}, "计算机等级考试报名", "计算机二级啥时候报名", "jisuanji erji"},
	{"篮球约球组队", "周末下午操场篮球场三缺一", []string{"篮球", "组队"}, "找人一起打篮球", "周末打篮球来人", "lanqiu zudui"},
	{"旧教材回收", "大一公共课教材回收，按本计价", []string{"教材", "回收"}, "课本回收再利用", "旧书回收有人要吗", "jiucai huishou"},
	{"校园网故障报修", "宿舍校园网连接不上，报修流程说明", []string{"校园网", "报修"}, "网络断网维修", "校园网连不上怎么办", "xiaoyuanwang baoxiu"},
	{"食堂新窗口推荐", "食堂三楼新开麻辣香锅窗口，人均二十", []string{"食堂", "美食"}, "餐厅新店测评", "食堂新开的窗口好吃吗", "shitang tuijian"},
	{"摄影社团招新", "摄影社团招新，欢迎喜欢拍照的同学", []string{"摄影", "社团"}, "拍照兴趣小组纳新", "摄影社招新了", "sheying zhaoxin"},
	{"兼职家教信息", "周末小学家教兼职，要求有耐心", []string{"兼职", "家教"}, "找家教工作", "周末家教兼职有吗", "jianzhi jiajiao"},
	{"自行车锁转让", "U型防盗车锁，全新未拆封", []string{"车锁", "二手"}, "单车防盗锁出售", "出个自行车锁", "zixingchesuo"},
	{"宿舍收纳箱", "可折叠收纳箱两个，搬宿舍用", []string{"收纳", "宿舍"}, "寝室整理箱", "宿舍收纳箱便宜卖", "shounaxiang"},
	{"期末复习占座", "期末周教室复习占座，互相体谅", []string{"复习", "占座"}, "考试周教室座位", "期末复习找座位", "qimo zhanzuo"},
	{"足球比赛观赛", "周六晚上足球比赛一起看直播", []string{"足球", "观赛"}, "看球赛找搭子", "周六一起看足球吗", "zuqiu guansai"},
}

// altQueries supplies distinct wording for the fifth query of the first five
// topics so that calibration and holdout texts never collide after
// normalization. Every alternative keeps the same topic/target semantics as
// the primary query for that topic.
var altQueries = map[int]struct {
	paraphrase, colloquial, typoPinyin string
}{
	0: {"不用的山地自行车想转手", "有辆闲置自行车想出手，有人要吗", "ershou zixingche chushou"},
	1: {"图书馆安静自习座位", "想去图书馆复习找空位", "tushuguan zixi zuowei"},
	2: {"微积分期末重点笔记", "高数期末复习资料谁有", "gaoshu qimo fuxi"},
	3: {"宿舍护眼台灯转让", "宿舍台灯便宜出有人要吗", "sushe taideng chushou"},
	4: {"校园卡丢失认领", "饭卡丢了去哪里领", "xiaoyuanka diushi renling"},
}

func docID(n int) string     { return fmt.Sprintf("10000000-0000-4000-8000-%012d", n) }
func channelID(n int) string { return fmt.Sprintf("20000000-0000-4000-8000-%012d", n+1) }

func main() {
	dir := flag.String("out", "testdata/search-eval", "output directory")
	flag.Parse()
	if err := os.MkdirAll(*dir, 0755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	base := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	var corpus []searchrelevance.EvalDocument
	id := 1
	for i, tp := range topics {
		for ch := 0; ch < 6; ch++ {
			title := tp.title
			body := tp.body
			if ch > 0 {
				title = fmt.Sprintf("%s（%d号分类）", tp.title, ch+1)
				body = fmt.Sprintf("%s；编号 HN-2026-%04d", tp.body, id)
			} else {
				body = fmt.Sprintf("%s；编号 HN-2026-%04d", tp.body, id)
			}
			corpus = append(corpus, searchrelevance.EvalDocument{
				PostID: docID(id), ChannelID: channelID(ch), Title: title, Body: body,
				Tags: tp.tags, PublishedAt: base.Add(time.Duration(i*6+ch) * time.Hour), Ordinal: int64(id),
			})
			id++
		}
	}
	var queries []searchrelevance.EvalQuery
	var qrels []searchrelevance.EvalJudgment
	qn := 0
	addQuery := func(category, text string, judgments map[string]int) {
		qn++
		split := "calibration"
		// First 15 of each 25 category queries are calibration; last 10 holdout.
		idx := qn - 1
		catIndex := idx / 25
		posInCat := idx % 25
		_ = catIndex
		if posInCat >= 15 {
			split = "holdout"
		}
		qid := fmt.Sprintf("q-%03d", qn)
		queries = append(queries, searchrelevance.EvalQuery{ID: qid, Text: text, Category: category, Split: split})
		for post, grade := range judgments {
			qrels = append(qrels, searchrelevance.EvalJudgment{QueryID: qid, PostID: post, Grade: grade})
		}
	}
	// 25 queries per category, derived from the 20 topics across channels.
	for i := 0; i < 25; i++ {
		tp := topics[i%len(topics)]
		ch := i % 6
		docIdx := (i%len(topics))*6 + ch + 1 // 1-based doc id in channel ch
		target := docID(docIdx)
		judgments := map[string]int{target: 3}
		title := tp.title
		if ch > 0 {
			title = fmt.Sprintf("%s（%d号分类）", tp.title, ch+1)
		}
		addQuery("exact", title, judgments)
	}
	for i := 0; i < 25; i++ {
		tp := topics[i%len(topics)]
		docIdx := (i%len(topics))*6 + (i % 6) + 1
		target := docID(docIdx)
		code := fmt.Sprintf("HN-2026-%04d", docIdx)
		_ = tp
		addQuery("identifier", code, map[string]int{target: 3})
	}
	for i := 0; i < 25; i++ {
		tp := topics[i%len(topics)]
		text := tp.paraphrase
		if i >= len(topics) {
			text = altQueries[i-len(topics)].paraphrase
		}
		docIdx := (i%len(topics))*6 + (i % 6) + 1
		target := docID(docIdx)
		addQuery("paraphrase", text, map[string]int{target: 3})
	}
	for i := 0; i < 25; i++ {
		tp := topics[i%len(topics)]
		text := tp.colloquial
		if i >= len(topics) {
			text = altQueries[i-len(topics)].colloquial
		}
		docIdx := (i%len(topics))*6 + (i % 6) + 1
		target := docID(docIdx)
		addQuery("colloquial", text, map[string]int{target: 3})
	}
	for i := 0; i < 25; i++ {
		tp := topics[i%len(topics)]
		text := tp.typoPinyin
		if i >= len(topics) {
			text = altQueries[i-len(topics)].typoPinyin
		}
		docIdx := (i%len(topics))*6 + (i % 6) + 1
		target := docID(docIdx)
		addQuery("typo_pinyin", text, map[string]int{target: 3})
	}
	garbage := []string{"asdfghjkl qwerty", "zzzzxxxxyyyy", "!!!???...", "1234567890abcdef", "lorem ipsum dolor", "xkcd 42", "~~~^^^&&&", "😀😀😀😀", "qqqwwwweee", "不存在的乱码词甲乙丙", "null null null", "0xdeadbeef", "pppppppp", "mmmmnnnn", "abcabcabcabc", "测试乱码一", "测试乱码二", "jkl;jkl;", "random gibberish", "%%%$$$###", "中文乱码不存在", "z9y8x7w6", "foo bar baz qux", "____----____", "final garbage token"}
	for _, g := range garbage {
		addQuery("garbage", g, map[string]int{})
	}
	// Enforce disjoint split vocabulary after the same normalization used by
	// evaluation and online queries. A duplicate across calibration and holdout
	// would leak holdout queries into calibration.
	calTexts := make(map[string]string)
	holdTexts := make(map[string]string)
	for _, q := range queries {
		norm := searchrelevance.NormalizeQuery(q.Text)
		if q.Split == "calibration" {
			if prev, ok := calTexts[norm]; ok {
				fmt.Fprintf(os.Stderr, "duplicate calibration query text: %s and %s\n", prev, q.ID)
				os.Exit(1)
			}
			calTexts[norm] = q.ID
		} else {
			if prev, ok := holdTexts[norm]; ok {
				fmt.Fprintf(os.Stderr, "duplicate holdout query text: %s and %s\n", prev, q.ID)
				os.Exit(1)
			}
			holdTexts[norm] = q.ID
		}
	}
	for norm, qid := range holdTexts {
		if prev, ok := calTexts[norm]; ok {
			fmt.Fprintf(os.Stderr, "calibration/holdout query text overlap: %s (%s/%s)\n", norm, prev, qid)
			os.Exit(1)
		}
	}
	write := func(name string, value any) string {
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
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	corpusHash := write("corpus.json", corpus)
	queriesHash := write("queries.json", queries)
	qrelsHash := write("qrels.json", qrels)
	manifest := searchrelevance.EvalManifest{
		Version: "search-eval-v2", Description: "Fixed synthetic phase-one offline evaluation set with disjoint calibration/holdout query texts",
		Source:       "Deterministic synthetic corpus and queries; no personal or production data",
		CorpusSHA256: corpusHash, QueriesSHA256: queriesHash, QrelsSHA256: qrelsHash,
	}
	write("manifest.json", manifest)
	fmt.Printf("wrote %d documents, %d queries, %d judgments to %s\n", len(corpus), len(queries), len(qrels), *dir)
}
