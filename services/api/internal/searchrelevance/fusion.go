package searchrelevance

import (
	"sort"
	"time"
)

// LiteralCandidate is one exact literal-route match produced from current
// visible content. Relevance keeps the existing 3/2/1 hierarchy (configurable
// weights are applied by the caller/SQL).
type LiteralCandidate struct {
	PostID          string
	ChannelID       string
	PublishedAt     time.Time
	Ordinal         int64
	Relevance       float64
	Exact           bool
	MatchedTitle    bool
	MatchedTags     bool
	MatchedBody     bool
	Title           string
	Body            string
	Tags            []string
	AuthorID        string
	Supplement      bool
	ExpansionSource string
	ExpansionWeight float64
}

// SemanticCandidate is one vector-route candidate after distance thresholding.
type SemanticCandidate struct {
	PostID      string
	ChannelID   string
	PublishedAt time.Time
	Ordinal     int64
	Distance    float64
	Title       string
	Body        string
	Tags        []string
	AuthorID    string
}

// FusedCandidate is the deterministic union of both routes.
type FusedCandidate struct {
	PostID       string
	ChannelID    string
	PublishedAt  time.Time
	Ordinal      int64
	Exact        bool
	MatchedTitle bool
	MatchedTags  bool
	MatchedBody  bool
	Title        string
	Body         string
	Tags         []string
	AuthorID     string

	LexRank       int     `json:"lexRank,omitempty"`
	SemRank       int     `json:"semRank,omitempty"`
	LexScore      float64 `json:"lexScore,omitempty"`
	SemScore      float64 `json:"semScore,omitempty"`
	Distance      float64 `json:"distance,omitempty"`
	FusedScore    float64 `json:"fusedScore"`
	GroupPosition int     `json:"groupPosition,omitempty"`

	// Phase-two fields. Supplement candidates come from bounded dictionary /
	// pinyin / typo expansion with reduced lexical weight.
	Supplement       bool     `json:"supplement,omitempty"`
	SupplementSource string   `json:"supplementSource,omitempty"`
	RankScore        float64  `json:"rankScore,omitempty"`
	RankAdjusted     bool     `json:"rankAdjusted,omitempty"`
	RerankScore      float64  `json:"rerankScore,omitempty"`
	RerankStatus     string   `json:"rerankStatus,omitempty"`
	Adjustments      []string `json:"adjustments,omitempty"`
}

// FinalScore is the ordering score used by fusion, grouping and cursor
// boundaries. Phase-one candidates never set RankAdjusted so FusedScore wins.
func (c FusedCandidate) FinalScore() float64 {
	if c.RankAdjusted {
		return c.RankScore
	}
	return c.FusedScore
}

// FusionConfig is the calibrated RRF parameter set.
type FusionConfig struct {
	K               float64
	LexicalWeight   float64
	SemanticWeight  float64
	ExactMatchBoost float64
	ExpansionWeight float64
}

func FusionConfigFrom(c Config) FusionConfig {
	e := c.Effective()
	return FusionConfig{K: e.RRFK, LexicalWeight: e.LexicalWeight, SemanticWeight: e.SemanticWeight, ExactMatchBoost: e.ExactMatchBoost, ExpansionWeight: e.ExpansionWeight}
}

// Fuse merges literal and semantic candidates by postId, applies equal-weight
// RRF (weights/k configurable), adds a deterministic exact-literal boost so
// literal exact hits can never fall below semantic-only hits, and sorts by
// fused score desc, publishedAt desc, ordinal desc, postId desc.
func Fuse(literal []LiteralCandidate, semantic []SemanticCandidate, cfg FusionConfig) []FusedCandidate {
	if cfg.K <= 0 {
		cfg.K = 60
	}
	if cfg.LexicalWeight <= 0 && cfg.SemanticWeight <= 0 {
		cfg.LexicalWeight, cfg.SemanticWeight = 1, 1
	}
	if cfg.ExpansionWeight <= 0 {
		cfg.ExpansionWeight = 0.45
	}
	byID := make(map[string]*FusedCandidate, len(literal)+len(semantic))
	order := make([]string, 0, len(literal)+len(semantic))
	// Literal route already arrives sorted by its route rank. Deduplicate while
	// keeping the best (first) literal rank.
	seenLex := make(map[string]bool, len(literal))
	lexRank := 0
	suppRank := 0
	applyLiteral := func(c LiteralCandidate, supplement bool) {
		if f := byID[c.PostID]; f == nil {
			f = &FusedCandidate{PostID: c.PostID, ChannelID: c.ChannelID, PublishedAt: c.PublishedAt.UTC(), Ordinal: c.Ordinal,
				Title: c.Title, Body: c.Body, Tags: append([]string(nil), c.Tags...), AuthorID: c.AuthorID}
			byID[c.PostID] = f
			order = append(order, c.PostID)
		} else {
			if f.Title == "" {
				f.Title = c.Title
			}
			if f.Body == "" {
				f.Body = c.Body
			}
			if len(f.Tags) == 0 && len(c.Tags) > 0 {
				f.Tags = append([]string(nil), c.Tags...)
			}
			if f.AuthorID == "" {
				f.AuthorID = c.AuthorID
			}
		}
		f := byID[c.PostID]
		if supplement {
			weight := c.ExpansionWeight
			if weight <= 0 {
				weight = cfg.ExpansionWeight
			}
			if f.LexRank == 0 {
				suppRank++
				f.LexRank = lexRank + suppRank
				f.LexScore = cfg.LexicalWeight * weight / (cfg.K + float64(lexRank+suppRank))
				f.Supplement = true
				f.SupplementSource = c.ExpansionSource
			}
		} else {
			lexRank++
			f.LexRank = lexRank
			f.LexScore = cfg.LexicalWeight / (cfg.K + float64(lexRank))
			f.Supplement = false
			f.SupplementSource = ""
		}
		f.Exact = f.Exact || c.Exact
		f.MatchedTitle = f.MatchedTitle || c.MatchedTitle
		f.MatchedTags = f.MatchedTags || c.MatchedTags
		f.MatchedBody = f.MatchedBody || c.MatchedBody
	}
	for _, c := range literal {
		if c.PostID == "" || c.Supplement || seenLex[c.PostID] {
			continue
		}
		seenLex[c.PostID] = true
		applyLiteral(c, false)
	}
	for _, c := range literal {
		if c.PostID == "" || !c.Supplement || seenLex[c.PostID] {
			continue
		}
		seenLex[c.PostID] = true
		applyLiteral(c, true)
	}
	seenSem := make(map[string]bool, len(semantic))
	semRank := 0
	for _, c := range semantic {
		if c.PostID == "" || seenSem[c.PostID] {
			continue
		}
		seenSem[c.PostID] = true
		semRank++
		f := byID[c.PostID]
		if f == nil {
			f = &FusedCandidate{PostID: c.PostID, ChannelID: c.ChannelID, PublishedAt: c.PublishedAt.UTC(), Ordinal: c.Ordinal,
				Title: c.Title, Body: c.Body, Tags: append([]string(nil), c.Tags...), AuthorID: c.AuthorID}
			byID[c.PostID] = f
			order = append(order, c.PostID)
		} else if f.AuthorID == "" {
			f.AuthorID = c.AuthorID
		}
		f.SemRank = semRank
		f.Distance = c.Distance
		f.SemScore = cfg.SemanticWeight / (cfg.K + float64(semRank))
	}
	out := make([]FusedCandidate, 0, len(order))
	for _, id := range order {
		f := byID[id]
		f.FusedScore = f.LexScore + f.SemScore
		if f.Exact {
			f.FusedScore += cfg.ExactMatchBoost
		}
		out = append(out, *f)
	}
	sortFused(out)
	return out
}

func sortFused(items []FusedCandidate) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.FinalScore() != b.FinalScore() {
			return a.FinalScore() > b.FinalScore()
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

func candidateBefore(a, b FusedCandidate) bool {
	if a.FinalScore() != b.FinalScore() {
		return a.FinalScore() > b.FinalScore()
	}
	if !a.PublishedAt.Equal(b.PublishedAt) {
		return a.PublishedAt.After(b.PublishedAt)
	}
	if a.Ordinal != b.Ordinal {
		return a.Ordinal > b.Ordinal
	}
	return a.PostID > b.PostID
}

// BuildGroupOrder returns the channel order fixed by the first page: each
// channel's best fused candidate determines its position. For a single-channel
// search the result is that one channel. Ties use the same deterministic
// candidate order.
func BuildGroupOrder(items []FusedCandidate, channelID string) []string {
	if channelID != "" {
		return []string{channelID}
	}
	leaders := make(map[string]FusedCandidate)
	for _, c := range items {
		if c.ChannelID == "" {
			continue
		}
		old, ok := leaders[c.ChannelID]
		if !ok || candidateBefore(c, old) {
			leaders[c.ChannelID] = c
		}
	}
	channels := make([]string, 0, len(leaders))
	for ch := range leaders {
		channels = append(channels, ch)
	}
	sort.SliceStable(channels, func(i, j int) bool {
		a, b := leaders[channels[i]], leaders[channels[j]]
		if candidateBefore(a, b) {
			return true
		}
		if candidateBefore(b, a) {
			return false
		}
		return channels[i] < channels[j]
	})
	return channels
}

// OrderByGroups arranges candidates contiguously by channel group. Unknown
// channels (not in groupOrder) are dropped; a single-channel search has one
// group. Inside each group candidates keep fused order.
func OrderByGroups(items []FusedCandidate, groupOrder []string) []FusedCandidate {
	pos := make(map[string]int, len(groupOrder))
	for i, ch := range groupOrder {
		if _, exists := pos[ch]; !exists {
			pos[ch] = i + 1
		}
	}
	out := make([]FusedCandidate, 0, len(items))
	for _, c := range items {
		p, ok := pos[c.ChannelID]
		if !ok {
			continue
		}
		c.GroupPosition = p
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.GroupPosition != b.GroupPosition {
			return a.GroupPosition < b.GroupPosition
		}
		return candidateBefore(a, b)
	})
	return out
}

// PageBoundary is the authenticated position of the last returned item. A
// continuation returns candidates strictly after this boundary in the fixed
// group/fused order.
type PageBoundary struct {
	Group       int
	FusedScore  float64
	PublishedAt time.Time
	Ordinal     int64
	PostID      string
}

// After reports whether candidate c lies strictly after boundary b.
func (b PageBoundary) After(c FusedCandidate) bool {
	if c.GroupPosition != b.Group {
		return c.GroupPosition > b.Group
	}
	if c.FinalScore() != b.FusedScore {
		return c.FinalScore() < b.FusedScore
	}
	if !c.PublishedAt.Equal(b.PublishedAt) {
		return c.PublishedAt.Before(b.PublishedAt)
	}
	if c.Ordinal != b.Ordinal {
		return c.Ordinal < b.Ordinal
	}
	return c.PostID < b.PostID
}

// PageAfterBoundary filters and returns up to limit+1 candidates after the
// boundary (lookahead included for nextCursor generation).
func PageAfterBoundary(items []FusedCandidate, boundary *PageBoundary, limit int) []FusedCandidate {
	out := make([]FusedCandidate, 0, limit+1)
	for _, c := range items {
		if boundary != nil && !boundary.After(c) {
			continue
		}
		out = append(out, c)
		if len(out) == limit+1 {
			break
		}
	}
	return out
}
