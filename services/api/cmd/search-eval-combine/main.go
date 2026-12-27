// search-eval-combine merges two frozen evaluation asset directories into a
// new frozen combined manifest. It never modifies the source directories and
// enforces unique IDs plus normalized calibration/holdout text disjointness.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func main() {
	part1 := flag.String("part1", "testdata/search-eval", "first frozen asset directory (phase-one v2)")
	part2 := flag.String("part2", "testdata/search-eval-phase2", "second frozen asset directory (phase-two)")
	out := flag.String("out", "testdata/search-eval-combined-v1", "output combined asset directory")
	holdoutOnly := flag.Bool("holdout-only", true, "include only holdout queries (avoids cross-asset calibration/holdout text collisions)")
	flag.Parse()
	a, err := searchrelevance.LoadEvalAssets(*part1)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid part1: %v\n", err)
		os.Exit(1)
	}
	b, err := searchrelevance.LoadEvalAssets(*part2)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid part2: %v\n", err)
		os.Exit(1)
	}
	docIDs := map[string]bool{}
	docs := make([]searchrelevance.EvalDocument, 0, len(a.Corpus)+len(b.Corpus))
	for _, part := range [][]searchrelevance.EvalDocument{a.Corpus, b.Corpus} {
		for _, d := range part {
			if d.PostID == "" || docIDs[d.PostID] {
				fmt.Fprintln(os.Stderr, "duplicate corpus post id across parts")
				os.Exit(1)
			}
			docIDs[d.PostID] = true
			docs = append(docs, d)
		}
	}
	qIDs := map[string]bool{}
	normSplit := map[string]map[string]string{"calibration": {}, "holdout": {}}
	queryKeyIdx := map[string]int{}
	queryIDRemap := map[string]string{}
	mergedDuplicates := 0
	queries := make([]searchrelevance.EvalQuery, 0, len(a.Queries)+len(b.Queries))
	for _, part := range [][]searchrelevance.EvalQuery{a.Queries, b.Queries} {
		for _, q := range part {
			if *holdoutOnly && q.Split != "holdout" {
				continue
			}
			if q.ID == "" || qIDs[q.ID] {
				fmt.Fprintln(os.Stderr, "duplicate query id across parts")
				os.Exit(1)
			}
			qIDs[q.ID] = true
			norm := searchrelevance.NormalizePhase2Query(q.Text)
			key := q.Split + "\x00" + norm
			if prev, ok := normSplit[q.Split][norm]; ok {
				existing := queries[queryKeyIdx[key]]
				if existing.Category != q.Category {
					fmt.Fprintf(os.Stderr, "normalized duplicate with conflicting category %s/%s\n", prev, q.ID)
					os.Exit(1)
				}
				queryIDRemap[q.ID] = prev
				mergedDuplicates++
				continue
			}
			normSplit[q.Split][norm] = q.ID
			queryKeyIdx[key] = len(queries)
			queryIDRemap[q.ID] = q.ID
			queries = append(queries, q)
		}
	}
	for norm, id := range normSplit["calibration"] {
		if other, ok := normSplit["holdout"][norm]; ok {
			fmt.Fprintf(os.Stderr, "normalized calibration/holdout overlap: %s/%s\n", id, other)
			os.Exit(1)
		}
	}
	qrels := make([]searchrelevance.EvalJudgment, 0, len(a.Qrels)+len(b.Qrels))
	qrelSeen := map[string]bool{}
	for _, part := range [][]searchrelevance.EvalJudgment{a.Qrels, b.Qrels} {
		for _, j := range part {
			mappedID, ok := queryIDRemap[j.QueryID]
			if !ok {
				if *holdoutOnly {
					continue
				}
				fmt.Fprintf(os.Stderr, "qrel references unknown query %s\n", j.QueryID)
				os.Exit(1)
			}
			key := mappedID + "\x00" + j.PostID
			if qrelSeen[key] {
				continue
			}
			qrelSeen[key] = true
			j.QueryID = mappedID
			qrels = append(qrels, j)
		}
	}
	if err := os.MkdirAll(*out, 0755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	writeJSON := func(name string, value any) []byte {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		raw = append(raw, '\n')
		if err := os.WriteFile(filepath.Join(*out, name), raw, 0644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return raw
	}
	corpusRaw := writeJSON("corpus.json", docs)
	queriesRaw := writeJSON("queries.json", queries)
	qrelsRaw := writeJSON("qrels.json", qrels)
	sha := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	manifest := map[string]any{
		"version":                   "search-eval-combined-v1",
		"description":               "Frozen combined phase-one v2 + phase-two v2 holdout asset for reproducible combined reporting (cross-asset calibration/holdout collisions excluded by holdout-only merge)",
		"source":                    "Deterministic merge of two fixed asset versions; no personal or production data",
		"corpusSha256":              sha(corpusRaw),
		"queriesSha256":             sha(queriesRaw),
		"qrelsSha256":               sha(qrelsRaw),
		"documentCount":             len(docs),
		"queryCount":                len(queries),
		"sourcePhase1Version":       a.Manifest.Version,
		"sourcePhase1QueriesSha256": a.Manifest.QueriesSHA256,
		"sourcePhase1CorpusSha256":  a.Manifest.CorpusSHA256,
		"sourcePhase2Version":       b.Manifest.Version,
		"sourcePhase2QueriesSha256": b.Manifest.QueriesSHA256,
		"sourcePhase2CorpusSha256":  b.Manifest.CorpusSHA256,
		"duplicateQueriesMerged":    mergedDuplicates,
		"holdoutOnly":               *holdoutOnly,
	}
	writeJSON("manifest.json", manifest)
	fmt.Printf("wrote combined assets: %d docs, %d queries to %s\n", len(docs), len(queries), *out)
}
