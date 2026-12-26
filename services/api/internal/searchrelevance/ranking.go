package searchrelevance

import (
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// RankingAdjustment describes one diversity/freshness/status score penalty.
type RankingAdjustment struct {
	PostID string  `json:"postId"`
	Reason string  `json:"reason"`
	Factor float64 `json:"factor"`
}

var (
	templateChannelSuffix = regexp.MustCompile(`[（(]\s*[0-9一二三四五六七八九十]+\s*号\s*分类\s*[)）]`)
	templateIdentifier    = regexp.MustCompile(`(?i)编号\s*[:：]?\s*[a-z0-9-]+`)
	templateDigitRun      = regexp.MustCompile(`[0-9]+`)
)

// TemplateKey normalizes near-duplicate/template titles and bodies so a
// group of copies differing only by channel suffix, identifier or digits is
// recognized deterministically.
func TemplateKey(title, body string) string {
	t := normalizePhase2(title)
	t = templateChannelSuffix.ReplaceAllString(t, "")
	t = templateIdentifier.ReplaceAllString(t, "")
	t = templateDigitRun.ReplaceAllString(t, "#")
	t = strings.Join(strings.Fields(t), " ")
	b := normalizePhase2(body)
	b = templateIdentifier.ReplaceAllString(b, "")
	b = templateDigitRun.ReplaceAllString(b, "#")
	b = strings.Join(strings.Fields(b), " ")
	// Bound body contribution to keep keys stable across long descriptions.
	br := []rune(b)
	if len(br) > 48 {
		b = string(br[:48])
	}
	if t == "" {
		return b
	}
	if b == "" {
		return t
	}
	return t + "\x1f" + b
}

// AdjustRanking applies deterministic diversity (near-duplicate template,
// same-author concentration), closed-status and per-channel freshness
// penalties. It expects candidates already sorted by their pre-adjustment
// score. Only rank scores are modified; nothing is deleted and exact matches
// are never penalized. The returned adjustments are observable in debug/logs.
func AdjustRanking(cands []FusedCandidate, analysis QueryAnalysis, cfg Config, now time.Time) ([]FusedCandidate, []RankingAdjustment) {
	e := cfg.Effective()
	if len(cands) == 0 {
		return cands, nil
	}
	// Initialize rank scores from the current ordering.
	for i := range cands {
		if !cands[i].RankAdjusted {
			cands[i].RankScore = cands[i].FinalScore()
			cands[i].RankAdjusted = true
		}
	}
	sortFused(cands)
	adjustments := make([]RankingAdjustment, 0, 8)
	record := func(postID, reason string, factor float64) {
		if factor >= 0.999999 || factor <= 0 {
			return
		}
		adjustments = append(adjustments, RankingAdjustment{PostID: postID, Reason: reason, Factor: factor})
	}
	queryWantsClosed := false
	for _, st := range analysis.Structured.Statuses {
		if st == "已售" || st == "已解决" || st == "已过期" {
			queryWantsClosed = true
		}
	}
	for _, neg := range analysis.Negations {
		if neg.Term == "已售" || neg.Term == "已解决" || neg.Term == "已过期" {
			queryWantsClosed = false
		}
	}
	if e.DiversityEnabled {
		templateSeen := map[string]int{}
		authorSeen := map[string]int{}
		kept := make([]FusedCandidate, 0, len(cands))
		for i := range cands {
			c := cands[i]
			tkey := TemplateKey(c.Title, c.Body)
			if tkey == "" {
				tkey = ""
			}
			// Caps apply within a channel group: near-duplicate/template posts in
			// different channels are retained so all-category search preserves
			// channel diversity and never removes another channel's core result.
			capTemplateKey := ""
			if tkey != "" {
				capTemplateKey = c.ChannelID + "" + tkey
			}
			capAuthorKey := ""
			if c.AuthorID != "" {
				capAuthorKey = c.ChannelID + "" + c.AuthorID
			}
			capTemplate := e.DiversityTemplateCap
			capAuthor := e.DiversityAuthorCap
			if c.Exact {
				if capTemplateKey != "" {
					templateSeen[capTemplateKey]++
				}
				if capAuthorKey != "" {
					authorSeen[capAuthorKey]++
				}
				kept = append(kept, c)
				continue
			}
			if capTemplateKey != "" && templateSeen[capTemplateKey] >= capTemplate {
				c.RankAdjusted = true
				c.RankScore = 0
				c.Adjustments = appendUniqueString(c.Adjustments, "template_cap")
				adjustments = append(adjustments, RankingAdjustment{PostID: c.PostID, Reason: "template_cap", Factor: 0})
				continue
			}
			if capAuthorKey != "" && authorSeen[capAuthorKey] >= capAuthor {
				c.RankAdjusted = true
				c.RankScore = 0
				c.Adjustments = appendUniqueString(c.Adjustments, "author_cap")
				adjustments = append(adjustments, RankingAdjustment{PostID: c.PostID, Reason: "author_cap", Factor: 0})
				continue
			}
			occ := 1
			if capTemplateKey != "" {
				occ = templateSeen[capTemplateKey] + 1
				templateSeen[capTemplateKey] = occ
			}
			authorOcc := 1
			if capAuthorKey != "" {
				authorOcc = authorSeen[capAuthorKey] + 1
				authorSeen[capAuthorKey] = authorOcc
			}
			factor := 1.0
			if e.TemplatePenalty < 1 && e.TemplatePenalty > 0 && occ > 1 {
				factor *= math.Pow(e.TemplatePenalty, float64(occ-1))
				c.Adjustments = appendUniqueString(c.Adjustments, "template_repeat")
			}
			if e.AuthorPenalty < 1 && e.AuthorPenalty > 0 && authorOcc > 1 {
				factor *= math.Pow(e.AuthorPenalty, float64(authorOcc-1))
				c.Adjustments = appendUniqueString(c.Adjustments, "author_repeat")
			}
			if factor < 1 {
				c.RankScore = c.RankScore * factor
				record(c.PostID, "diversity", factor)
			}
			kept = append(kept, c)
		}
		cands = kept
	}
	if e.DiversityEnabled && e.ClosedStatusPenalty < 1 && e.ClosedStatusPenalty >= 0 && !queryWantsClosed {
		for i := range cands {
			c := &cands[i]
			if c.Exact {
				continue
			}
			all := c.Title + " " + strings.Join(c.Tags, " ") + " " + c.Body
			statuses := StatusTagsFromText(all)
			if containsString(statuses, "已售") || containsString(statuses, "已解决") || containsString(statuses, "已过期") {
				c.RankScore = c.RankScore * e.ClosedStatusPenalty
				c.Adjustments = appendUniqueString(c.Adjustments, "closed_status")
				record(c.PostID, "closed_status", e.ClosedStatusPenalty)
			}
		}
	}
	if e.FreshnessEnabled {
		freshnessNow := now
		if anchor := e.FreshnessAnchor(now); !anchor.IsZero() {
			freshnessNow = anchor
		}
		for i := range cands {
			c := &cands[i]
			if c.Exact || c.PublishedAt.IsZero() {
				continue
			}
			hours, ok := e.ChannelFreshnessHours[c.ChannelID]
			if len(e.ChannelFreshnessHours) > 0 {
				if !ok || hours <= 0 {
					continue
				}
			} else {
				hours = e.FreshnessHalfLifeHrs
			}
			if hours <= 0 {
				continue
			}
			ageHours := freshnessNow.Sub(c.PublishedAt).Hours()
			if ageHours <= 0 {
				continue
			}
			factor := math.Pow(0.5, ageHours/hours)
			if factor < e.FreshnessMinFactor {
				factor = e.FreshnessMinFactor
			}
			if factor >= 0.999999 {
				continue
			}
			c.RankScore = c.RankScore * factor
			c.Adjustments = appendUniqueString(c.Adjustments, "freshness")
			record(c.PostID, "freshness", factor)
		}
	}
	if len(adjustments) > 0 {
		sortFused(cands)
	}
	return cands, adjustments
}

// ApplyRerank blends normalized rerank scores into the fused candidates. Only
// the top N candidates are affected; the exact-match boost remains untouched
// so authoritative exact hits cannot be pushed below non-exact results.
func ApplyRerank(cands []FusedCandidate, normalized map[string]float64, scale float64) {
	if len(normalized) == 0 || scale <= 0 {
		return
	}
	for i := range cands {
		c := &cands[i]
		if !c.RankAdjusted {
			c.RankScore = c.FinalScore()
			c.RankAdjusted = true
		}
		if score, ok := normalized[c.PostID]; ok {
			c.RerankScore = score
			c.RankScore += scale * score
		}
	}
	sortFused(cands)
}

// PerformanceShare stats the first page's template/author concentration for
// acceptance reporting (not used to mutate results).
func ConcentrationShares(items []FusedCandidate, limit int) (templateShare, authorShare float64) {
	if len(items) == 0 || limit <= 0 {
		return 0, 0
	}
	if limit > len(items) {
		limit = len(items)
	}
	templateCount := map[string]int{}
	authorCount := map[string]int{}
	for _, c := range items[:limit] {
		key := TemplateKey(c.Title, c.Body)
		if key != "" && key != "\x1f" {
			templateCount[key]++
		}
		if c.AuthorID != "" {
			authorCount[c.AuthorID]++
		}
	}
	maxT, maxA := 0, 0
	for _, n := range templateCount {
		if n > maxT {
			maxT = n
		}
	}
	for _, n := range authorCount {
		if n > maxA {
			maxA = n
		}
	}
	return float64(maxT) / float64(limit), float64(maxA) / float64(limit)
}

var _ = utf8.RuneCountInString
