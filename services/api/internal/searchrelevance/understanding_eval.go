package searchrelevance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var fixedUnderstandingEvalTime = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

// UnderstandingExpectation is the frozen annotation for one query.
type UnderstandingExpectation struct {
	Extractions []string `json:"extractions"`
	Negations   []string `json:"negations"`
	Intent      string   `json:"intent"`
}

type UnderstandingQuery struct {
	ID       string                   `json:"id"`
	Split    string                   `json:"split"`
	Text     string                   `json:"text"`
	Expected UnderstandingExpectation `json:"expected"`
}

type UnderstandingAssets struct {
	Version string               `json:"version"`
	Queries []UnderstandingQuery `json:"queries"`
}

type UnderstandingManifest struct {
	Version          string `json:"version"`
	Source           string `json:"source"`
	QueriesSHA256    string `json:"queriesSha256"`
	QueryCount       int    `json:"queryCount"`
	CalibrationCount int    `json:"calibrationCount"`
	HoldoutCount     int    `json:"holdoutCount"`
}

// LoadUnderstandingAssets loads the frozen annotation asset and verifies the
// manifest hash and split disjointness.
func LoadUnderstandingAssets(dir string) (UnderstandingAssets, error) {
	var assets UnderstandingAssets
	var manifest UnderstandingManifest
	rawManifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return assets, err
	}
	if err = json.Unmarshal(rawManifest, &manifest); err != nil {
		return assets, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "annotated.json"))
	if err != nil {
		return assets, err
	}
	if err = json.Unmarshal(raw, &assets); err != nil {
		return assets, err
	}
	if assets.Version == "" || len(assets.Queries) == 0 {
		return assets, fmt.Errorf("empty understanding assets")
	}
	if manifest.Version != assets.Version {
		return assets, fmt.Errorf("understanding manifest version mismatch")
	}
	if manifest.QueriesSHA256 != "" {
		// Hash the compact query array exactly as documented in the manifest.
		compact, err := json.Marshal(assets.Queries)
		if err != nil {
			return assets, err
		}
		sum := sha256.Sum256(compact)
		if hex.EncodeToString(sum[:]) != manifest.QueriesSHA256 {
			return assets, fmt.Errorf("understanding queries sha256 mismatch")
		}
	}
	seen := make(map[string]bool, len(assets.Queries))
	normBySplit := map[string]map[string]string{"calibration": {}, "holdout": {}}
	for _, q := range assets.Queries {
		if q.ID == "" || q.Text == "" || seen[q.ID] || (q.Split != "calibration" && q.Split != "holdout") || q.Expected.Intent == "" {
			return assets, fmt.Errorf("invalid understanding query %q", q.ID)
		}
		seen[q.ID] = true
		norm := NormalizeText(SimplifyChinese(q.Text))
		if prev, ok := normBySplit[q.Split][norm]; ok {
			return assets, fmt.Errorf("duplicate understanding query text %s and %s", prev, q.ID)
		}
		normBySplit[q.Split][norm] = q.ID
	}
	for norm, id := range normBySplit["calibration"] {
		if other, ok := normBySplit["holdout"][norm]; ok {
			return assets, fmt.Errorf("calibration/holdout understanding overlap %s/%s", id, other)
		}
	}
	return assets, nil
}

type ExtractionMetrics struct {
	TP        int     `json:"tp"`
	FP        int     `json:"fp"`
	FN        int     `json:"fn"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

type IntentMetrics struct {
	Total    int                `json:"total"`
	Correct  int                `json:"correct"`
	Accuracy float64            `json:"accuracy"`
	PerClass map[string]float64 `json:"perClass,omitempty"`
}

type UnderstandingReport struct {
	Version               string            `json:"version"`
	Split                 string            `json:"split"`
	Queries               int               `json:"queries"`
	Extraction            ExtractionMetrics `json:"extraction"`
	Negation              ExtractionMetrics `json:"negation"`
	Intent                IntentMetrics     `json:"intent"`
	RouteCounts           map[string]int    `json:"routeCounts,omitempty"`
	ExtractionPass        bool              `json:"extractionF1Pass"`
	NegationRecallPass    bool              `json:"negationRecallPass"`
	NegationPrecisionPass bool              `json:"negationPrecisionPass"`
	IntentPass            bool              `json:"intentAccuracyPass"`
	OverallPass           bool              `json:"overallPass"`
	Mismatches            []string          `json:"mismatches,omitempty"`
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func f1From(metrics ExtractionMetrics) float64 {
	if metrics.Precision+metrics.Recall == 0 {
		return 0
	}
	return 2 * metrics.Precision * metrics.Recall / (metrics.Precision + metrics.Recall)
}

// EvaluateUnderstanding runs the deterministic query analyzer over the frozen
// annotation asset. Calibration is for rule tuning; holdout is acceptance.
func EvaluateUnderstanding(assets UnderstandingAssets, dict *Dictionary, cfg Config, split string) UnderstandingReport {
	if dict == nil {
		dict = DefaultDictionary()
	}
	e := cfg.Effective()
	report := UnderstandingReport{
		Version: assets.Version, Split: split, RouteCounts: map[string]int{},
	}
	var extP, extR, negP, negR int
	intentCorrect := 0
	perClassCorrect := map[string]int{}
	perClassTotal := map[string]int{}
	now := fixedUnderstandingEvalTime
	for _, q := range assets.Queries {
		if split != "" && q.Split != split {
			continue
		}
		report.Queries++
		a := AnalyzeQuery(q.Text, dict, e, now)
		report.RouteCounts[a.Route]++
		// Extraction tags (micro F1 over set tags).
		wantTags := map[string]bool{}
		for _, tag := range q.Expected.Extractions {
			wantTags[tag] = true
		}
		gotTags := map[string]bool{}
		for _, tag := range a.Structured.Tags {
			gotTags[tag] = true
		}
		tp := 0
		for tag := range gotTags {
			if wantTags[tag] {
				tp++
			} else if len(report.Mismatches) < 25 {
				report.Mismatches = append(report.Mismatches, fmt.Sprintf("%s extraction unexpected %s", q.ID, tag))
			}
		}
		fp := len(gotTags) - tp
		fn := 0
		for tag := range wantTags {
			if !gotTags[tag] {
				fn++
				if len(report.Mismatches) < 25 {
					report.Mismatches = append(report.Mismatches, fmt.Sprintf("%s extraction missing %s", q.ID, tag))
				}
			}
		}
		extP += tp
		extR += tp + fn
		report.Extraction.TP += tp
		report.Extraction.FP += fp
		report.Extraction.FN += fn
		// Negations (canonical normalized terms).
		wantNeg := map[string]bool{}
		for _, n := range q.Expected.Negations {
			wantNeg[NormalizeQuery(SimplifyChinese(n))] = true
		}
		gotNeg := map[string]bool{}
		for _, n := range a.Negations {
			gotNeg[n.Normalized] = true
		}
		ntp := 0
		for n := range gotNeg {
			if wantNeg[n] {
				ntp++
			} else if len(report.Mismatches) < 25 {
				report.Mismatches = append(report.Mismatches, fmt.Sprintf("%s negation unexpected %s", q.ID, n))
			}
		}
		nfp := len(gotNeg) - ntp
		nfn := 0
		for n := range wantNeg {
			if !gotNeg[n] {
				nfn++
				if len(report.Mismatches) < 25 {
					report.Mismatches = append(report.Mismatches, fmt.Sprintf("%s negation missing %s", q.ID, n))
				}
			}
		}
		negP += ntp + nfp
		negR += ntp + nfn
		report.Negation.TP += ntp
		report.Negation.FP += nfp
		report.Negation.FN += nfn
		// Intent.
		report.Intent.Total++
		perClassTotal[q.Expected.Intent]++
		if a.Intent == q.Expected.Intent {
			report.Intent.Correct++
			intentCorrect++
			perClassCorrect[q.Expected.Intent]++
		} else if len(report.Mismatches) < 25 {
			report.Mismatches = append(report.Mismatches, fmt.Sprintf("%s intent got %s want %s", q.ID, a.Intent, q.Expected.Intent))
		}
	}
	report.Extraction.Precision = ratio(report.Extraction.TP, report.Extraction.TP+report.Extraction.FP)
	report.Extraction.Recall = ratio(report.Extraction.TP, report.Extraction.TP+report.Extraction.FN)
	report.Extraction.F1 = f1From(report.Extraction)
	report.Negation.Precision = ratio(report.Negation.TP, report.Negation.TP+report.Negation.FP)
	report.Negation.Recall = ratio(report.Negation.TP, report.Negation.TP+report.Negation.FN)
	report.Negation.F1 = f1From(report.Negation)
	report.Intent.Accuracy = ratio(report.Intent.Correct, report.Intent.Total)
	report.Intent.PerClass = make(map[string]float64, len(perClassTotal))
	for class, total := range perClassTotal {
		report.Intent.PerClass[class] = ratio(perClassCorrect[class], total)
	}
	report.ExtractionPass = report.Extraction.F1 >= 0.90
	report.NegationRecallPass = report.Negation.Recall >= 0.90
	report.NegationPrecisionPass = report.Negation.Precision >= 0.85
	report.IntentPass = report.Intent.Accuracy >= 0.85
	report.OverallPass = report.ExtractionPass && report.NegationRecallPass && report.NegationPrecisionPass && report.IntentPass
	return report
}

// UnderstandingSplitReport reports calibration and holdout with acceptance on
// the holdout split only.
type UnderstandingSplitReport struct {
	Version     string              `json:"version"`
	Dictionary  string              `json:"dictionaryVersion"`
	Calibration UnderstandingReport `json:"calibration"`
	Holdout     UnderstandingReport `json:"holdout"`
	AllPass     bool                `json:"allPass"`
}

func RunUnderstandingEval(assets UnderstandingAssets, dict *Dictionary, cfg Config) UnderstandingSplitReport {
	cal := EvaluateUnderstanding(assets, dict, cfg, "calibration")
	hold := EvaluateUnderstanding(assets, dict, cfg, "holdout")
	return UnderstandingSplitReport{
		Version: assets.Version, Dictionary: dictVersion(dict),
		Calibration: cal, Holdout: hold, AllPass: cal.OverallPass && hold.OverallPass,
	}
}

func dictVersion(d *Dictionary) string {
	if d == nil {
		return DefaultDictionaryVersion
	}
	return d.Version + ":" + d.Digest
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var _ = strings.TrimSpace
