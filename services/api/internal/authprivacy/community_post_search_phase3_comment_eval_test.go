package authprivacy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

type commentEvalManifest struct {
	Version       string `json:"version"`
	Description   string `json:"description"`
	CorpusSHA256  string `json:"corpusSha256"`
	QueriesSHA256 string `json:"queriesSha256"`
	QrelsSHA256   string `json:"qrelsSha256"`
}

type commentEvalCorpus struct {
	CommentID   string `json:"commentId"`
	PostID      string `json:"postId"`
	RootComment string `json:"rootCommentId"`
	Body        string `json:"body"`
	PublishedAt string `json:"publishedAt"`
	AuthorID    string `json:"authorId"`
	ChannelID   string `json:"channelId"`
	parsedAt    time.Time
}

type commentEvalQuery struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Category string `json:"category"`
	Split    string `json:"split"`
}

type commentEvalQrel struct {
	QueryID   string `json:"queryId"`
	CommentID string `json:"commentId"`
	Grade     int    `json:"grade"`
}

func canonicalFileSHA(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func loadCommentEvalAssets(t *testing.T, dir string) (commentEvalManifest, []commentEvalCorpus, []commentEvalQuery, []commentEvalQrel) {
	t.Helper()
	var manifest commentEvalManifest
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	for name, expected := range map[string]string{
		"corpus.json": manifest.CorpusSHA256, "queries.json": manifest.QueriesSHA256, "qrels.json": manifest.QrelsSHA256,
	} {
		actual, err := canonicalFileSHA(filepath.Join(dir, name))
		if err != nil || actual != expected {
			t.Fatalf("comment eval asset %s hash mismatch: %v", name, err)
		}
	}
	var corpus []commentEvalCorpus
	var queries []commentEvalQuery
	var qrels []commentEvalQrel
	for name, out := range map[string]any{"corpus.json": &corpus, "queries.json": &queries, "qrels.json": &qrels} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || json.Unmarshal(raw, out) != nil {
			t.Fatalf("comment eval asset load failed: %s", name)
		}
	}
	bySplit := map[string]map[string]string{"calibration": {}, "holdout": {}}
	seenQuery := map[string]bool{}
	for i := range corpus {
		parsed, err := time.Parse(time.RFC3339, corpus[i].PublishedAt)
		if err != nil || corpus[i].CommentID == "" {
			t.Fatalf("invalid comment eval corpus row %d", i)
		}
		corpus[i].parsedAt = parsed.UTC()
	}
	for _, q := range queries {
		norm := searchrelevance.NormalizeQuery(q.Text)
		if q.ID == "" || norm == "" || seenQuery[q.ID] || (q.Split != "calibration" && q.Split != "holdout") {
			t.Fatalf("invalid comment eval query: %+v", q)
		}
		seenQuery[q.ID] = true
		if prev, ok := bySplit[q.Split][norm]; ok {
			t.Fatalf("duplicate normalized comment query %s/%s", prev, q.ID)
		}
		bySplit[q.Split][norm] = q.ID
	}
	for norm, id := range bySplit["calibration"] {
		if other, ok := bySplit["holdout"][norm]; ok {
			t.Fatalf("comment eval calibration/holdout overlap %s/%s", id, other)
		}
	}
	knownComment := map[string]bool{}
	for _, c := range corpus {
		knownComment[c.CommentID] = true
	}
	for _, rel := range qrels {
		if !seenQuery[rel.QueryID] || !knownComment[rel.CommentID] || rel.Grade < 0 || rel.Grade > 3 {
			t.Fatalf("invalid comment eval qrel: %+v", rel)
		}
	}
	return manifest, corpus, queries, qrels
}

func commentEvalDCG(grades []int) float64 {
	total := 0.0
	for i, g := range grades {
		if i >= 10 {
			break
		}
		gain := []float64{0, 1, 3, 7}[g]
		total += gain / math.Log2(float64(i+2))
	}
	return total
}

// literalCommentRank mirrors the SQL comment-search literal relevance rule:
// exact body 3, prefix 2, substring 1; order rank desc, published desc, id desc.
func literalCommentRank(corpus []commentEvalCorpus, keyword string) []string {
	needle := strings.ToLower(keyword)
	type scored struct {
		id   string
		rank int
		at   time.Time
	}
	matches := make([]scored, 0, 16)
	for _, c := range corpus {
		body := strings.ToLower(c.Body)
		pos := strings.Index(body, needle)
		if needle == "" || pos < 0 {
			continue
		}
		rank := 1
		if body == needle {
			rank = 3
		} else if pos == 0 {
			rank = 2
		}
		matches = append(matches, scored{id: c.CommentID, rank: rank, at: c.parsedAt})
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].rank != matches[j].rank {
			return matches[i].rank > matches[j].rank
		}
		if !matches[i].at.Equal(matches[j].at) {
			return matches[i].at.After(matches[j].at)
		}
		return matches[i].id > matches[j].id
	})
	ids := make([]string, len(matches))
	for i := range matches {
		ids[i] = matches[i].id
	}
	return ids
}

func evaluateCommentLiteral(corpus []commentEvalCorpus, queries []commentEvalQuery, qrels []commentEvalQrel, split string) map[string]any {
	qrelsByQuery := map[string]map[string]int{}
	for _, rel := range qrels {
		if qrelsByQuery[rel.QueryID] == nil {
			qrelsByQuery[rel.QueryID] = map[string]int{}
		}
		qrelsByQuery[rel.QueryID][rel.CommentID] = rel.Grade
	}
	ndcgSum, hitSum, zeroCount := 0.0, 0.0, 0
	queryCount := 0
	for _, q := range queries {
		if split != "" && q.Split != split {
			continue
		}
		queryCount++
		ids := literalCommentRank(corpus, q.Text)
		if len(ids) == 0 {
			zeroCount++
		}
		rel := qrelsByQuery[q.ID]
		grades := make([]int, 0, len(ids))
		ideal := make([]int, 0, len(rel))
		for i, id := range ids {
			if i >= 10 {
				break
			}
			grades = append(grades, rel[id])
		}
		for _, g := range rel {
			ideal = append(ideal, g)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(ideal)))
		idcg := commentEvalDCG(ideal)
		dcg := commentEvalDCG(grades)
		if idcg > 0 {
			ndcgSum += dcg / idcg
		} else if dcg == 0 {
			ndcgSum += 1
		}
		hit := 0.0
		for i, id := range ids {
			if i >= 10 {
				break
			}
			if rel[id] > 0 {
				hit = 1.0
				break
			}
		}
		hitSum += hit
	}
	metrics := map[string]any{"queries": queryCount, "zeroResults": zeroCount}
	if queryCount > 0 {
		metrics["ndcgAt10"] = ndcgSum / float64(queryCount)
		metrics["top10HitRate"] = hitSum / float64(queryCount)
	}
	return metrics
}

func TestPhase3CommentSearchOfflineEvalHoldsFrozenAssets(t *testing.T) {
	dir := filepath.Join("..", "..", "testdata", "search-eval-phase3-comments")
	manifest, corpus, queries, qrels := loadCommentEvalAssets(t, dir)
	if manifest.Version != "search-eval-phase3-comments-v1" {
		t.Fatalf("unexpected comment eval version: %s", manifest.Version)
	}
	calibration := evaluateCommentLiteral(corpus, queries, qrels, "calibration")
	holdout := evaluateCommentLiteral(corpus, queries, qrels, "holdout")
	all := evaluateCommentLiteral(corpus, queries, qrels, "")
	// Frozen literal baseline (no semantic expansion) recorded at creation:
	// calibration nDCG@10 0.9336 / hit 1.0; holdout nDCG@10 0.5835 / hit 0.6.
	if calibration["ndcgAt10"].(float64) < 0.93 || calibration["top10HitRate"].(float64) < 1.0 {
		t.Fatalf("comment eval calibration regressed: %+v", calibration)
	}
	if holdout["ndcgAt10"].(float64) < 0.58 || holdout["top10HitRate"].(float64) < 0.6 {
		t.Fatalf("comment eval holdout regressed: %+v", holdout)
	}
	if all["zeroResults"].(int) != 2 {
		t.Fatalf("comment eval zero-result baseline changed: %+v", all)
	}
	report := map[string]any{
		"version": "search-eval-phase3-comments-v1", "split": map[string]any{"calibration": calibration, "holdout": holdout, "all": all},
		"assetSHA256": map[string]string{
			"corpus": manifest.CorpusSHA256, "queries": manifest.QueriesSHA256, "qrels": manifest.QrelsSHA256,
		},
		"note": "literal comment ranking baseline; visibility/block/moderation/deletion/C Gate covered by PostgreSQL integration tests",
	}
	if out := strings.TrimSpace(os.Getenv("SEARCH_PHASE3_EVAL_OUT")); out != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
