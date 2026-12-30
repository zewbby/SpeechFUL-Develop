package hotrank

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"time"
)

// scoreSQL computes every channel's top candidate_limit and the merged global
// "all" top candidate_limit for bucket_unix $1. All arithmetic is numeric.
// Parameters:
//
//	$1  bucket unix seconds (bigint, trusted bucket time T)
//	$2  window hours (integer)
//	$3  half-life hours (bigint)
//	$4  new-account days (integer)
//	$5  new-account weight (text, cast to numeric)
//	$6  compression: "none" or "ln" (text)
//	$7  smoothing k (bigint)
//	$8  like weight (bigint)
//	$9  favorite weight (bigint)
//	$10 discussion weight (bigint)
//	$11 candidate limit (integer)
const scoreSQL = `
WITH recent_posts AS MATERIALIZED (
    SELECT p.post_id, p.channel_id, p.owner_account_id, p.published_at
    FROM c_posts.posts p
    JOIN c_posts.publication_tasks pt ON pt.post_id = p.post_id
    JOIN c_posts.attempt_contents body ON body.task_id = pt.task_id AND body.version = p.published_attempt_version
    WHERE p.visibility = 'PUBLISHED'
      AND NOT p.moderation_hidden
      AND p.deleted_at IS NULL
      AND body.erased_at IS NULL
      AND p.published_at > to_timestamp($1::bigint) - make_interval(hours => $2::integer)
      AND p.published_at <= to_timestamp($1::bigint)
), events AS (
    SELECT p.post_id, 'like'::text AS kind, l.account_id AS actor,
        COALESCE(l.liked_at, p.published_at) AS happened_at, $8::bigint AS weight
    FROM recent_posts p
    JOIN c_posts.post_likes l ON l.post_id = p.post_id AND l.account_id <> p.owner_account_id
    WHERE COALESCE(l.liked_at, p.published_at) > to_timestamp($1::bigint) - make_interval(hours => $2::integer)
      AND COALESCE(l.liked_at, p.published_at) <= to_timestamp($1::bigint)
    UNION ALL
    SELECT p.post_id, 'favorite'::text, f.account_id, f.saved_at, $9::bigint
    FROM recent_posts p
    JOIN c_posts.post_favorites f ON f.post_id = p.post_id AND f.account_id <> p.owner_account_id
    WHERE f.saved_at > to_timestamp($1::bigint) - make_interval(hours => $2::integer)
      AND f.saved_at <= to_timestamp($1::bigint)
    UNION ALL
    SELECT d.post_id, 'discussion'::text, d.actor, d.happened_at, $10::bigint
    FROM (
        SELECT p.post_id, t.owner_account_id AS actor, min(a.terminal_at) AS happened_at
        FROM recent_posts p
        JOIN c_comments.tasks t ON t.post_id = p.post_id AND t.owner_account_id <> p.owner_account_id
        JOIN c_comments.attempts a ON a.task_id = t.task_id
        WHERE a.state = 'PUBLISHED'
          AND a.terminal_at > to_timestamp($1::bigint) - make_interval(hours => $2::integer)
          AND a.terminal_at <= to_timestamp($1::bigint)
          AND t.deleted_at IS NULL
          AND NOT t.moderation_hidden
          AND NOT EXISTS (
              SELECT 1 FROM c_comments.tasks root
              WHERE root.comment_id = t.root_comment_id
                AND (root.deleted_at IS NOT NULL OR root.moderation_hidden)
          )
        GROUP BY p.post_id, t.owner_account_id
    ) d
), weighted AS (
    SELECT e.post_id,
        SUM(
            e.weight::numeric
            * CASE WHEN acc.registered_at IS NOT NULL
                     AND acc.registered_at > to_timestamp($1::bigint) - make_interval(days => $4::integer)
                   THEN ($5::text)::numeric ELSE 1::numeric END
            * power(2::numeric, -EXTRACT(EPOCH FROM (to_timestamp($1::bigint) - e.happened_at)) / ($3::bigint * 3600))
        ) AS w,
        COUNT(*)::integer AS n,
        (COUNT(*) FILTER (WHERE e.kind = 'like'))::integer AS like_count,
        (COUNT(*) FILTER (WHERE e.kind = 'favorite'))::integer AS fav_count,
        (COUNT(*) FILTER (WHERE e.kind = 'discussion'))::integer AS comment_count
    FROM events e
    JOIN c_auth.accounts acc ON acc.account_id = e.actor
    LEFT JOIN c_auth.account_restrictions ar ON ar.account_id = e.actor
    WHERE NOT (
        COALESCE(ar.ban_state, 'NONE') = 'BANNED'
        AND (ar.ban_ends_at IS NULL OR ar.ban_ends_at > to_timestamp($1::bigint))
    )
    GROUP BY e.post_id
), scored AS (
    SELECT p.channel_id::text AS channel_id, p.post_id, p.published_at,
        ROUND(
            (CASE WHEN $6::text = 'ln' THEN ln(1 + w.w) ELSE w.w END)
            * w.n::numeric / (w.n::numeric + $7::bigint),
            8
        ) AS hot_score,
        w.like_count, w.fav_count, w.comment_count
    FROM recent_posts p
    JOIN weighted w ON w.post_id = p.post_id
), channel_ranked AS (
    SELECT channel_id, post_id, published_at, hot_score, like_count, fav_count, comment_count,
        ROW_NUMBER() OVER (
            PARTITION BY channel_id
            ORDER BY hot_score DESC, published_at ASC, post_id ASC
        ) AS rank
    FROM scored
), channel_candidates AS (
    SELECT channel_id, post_id, published_at, hot_score, like_count, fav_count, comment_count, rank
    FROM channel_ranked
    WHERE rank <= $11::integer
), all_candidates AS (
    SELECT 'all'::text AS channel_id, post_id, published_at, hot_score, like_count, fav_count, comment_count,
        ROW_NUMBER() OVER (ORDER BY hot_score DESC, published_at ASC, post_id ASC) AS rank
    FROM channel_candidates
)
SELECT channel_id, rank::integer, post_id::text, hot_score::text, like_count, fav_count, comment_count
FROM (
    SELECT channel_id, post_id, hot_score, like_count, fav_count, comment_count, rank
    FROM channel_candidates
    UNION ALL
    SELECT channel_id, post_id, hot_score, like_count, fav_count, comment_count, rank
    FROM all_candidates
    WHERE rank <= $11::integer
) merged
ORDER BY channel_id, rank`

// Account is the reference-model view of the account facts used by scoring.
type Account struct {
	ID           string
	RegisteredAt time.Time // zero means NULL
	BanState     string    // "NONE" or "BANNED"
	BanEndsAt    time.Time // zero means NULL (permanent when BANNED)
}

// Like is one post_likes row. A zero LikedAt mirrors NULL liked_at and decays
// from the post's PublishedAt.
type Like struct {
	ActorID string
	LikedAt time.Time
}

// Favorite is one post_favorites row.
type Favorite struct {
	ActorID string
	SavedAt time.Time
}

// Comment is one published comment task joined to its published attempt.
type Comment struct {
	ID               string
	ActorID          string
	TerminalAt       time.Time
	Deleted          bool
	ModerationHidden bool
	RootID           string // empty for a root comment
}

// CommentState describes the root-visibility state of a comment ID.
type CommentState struct {
	Deleted          bool
	ModerationHidden bool
}

// Post is the reference-model view of a candidate post and its interactions.
type Post struct {
	PostID           string
	ChannelID        string
	AuthorID         string
	PublishedAt      time.Time
	Visibility       string // "PUBLISHED"
	ModerationHidden bool
	Deleted          bool
	BodyErased       bool
	Likes            []Like
	Favorites        []Favorite
	Comments         []Comment
	CommentStates    map[string]CommentState
}

// ScoreResult is the rounded score and audit counts for one post.
type ScoreResult struct {
	HotScore     string
	LikeCount    int
	FavCount     int
	CommentCount int
}

// Ranked is one ranked candidate row; Rank starts at 1 per channel.
type Ranked struct {
	ChannelID    string
	Rank         int
	PostID       string
	HotScore     string
	LikeCount    int
	FavCount     int
	CommentCount int
}

// ScorePost mirrors scoreSQL for one post and bucket T. It returns ok=false when
// the post is not a candidate or has no valid interaction.
func ScorePost(post Post, accounts map[string]Account, T time.Time, policy Policy) (ScoreResult, bool) {
	if post.Visibility != "PUBLISHED" || post.ModerationHidden || post.Deleted || post.BodyErased {
		return ScoreResult{}, false
	}
	if !inScoreWindow(post.PublishedAt, T, policy) {
		return ScoreResult{}, false
	}
	w := new(big.Rat)
	likeCount, favCount, commentCount := 0, 0, 0
	add := func(kindWeight int, actor string, at time.Time) bool {
		account, ok := accounts[actor]
		if !ok {
			return false
		}
		accountWeight := accountWeightAt(account, T, policy)
		if accountWeight == nil {
			return false
		}
		term := big.NewRat(int64(kindWeight), 1)
		term.Mul(term, accountWeight)
		term.Mul(term, decayAt(at, T, policy.HalfLifeHours))
		w.Add(w, term)
		return true
	}
	for _, like := range post.Likes {
		if like.ActorID == post.AuthorID {
			continue
		}
		at := like.LikedAt
		if at.IsZero() {
			at = post.PublishedAt
		}
		if !inScoreWindow(at, T, policy) {
			continue
		}
		if add(policy.Like, like.ActorID, at) {
			likeCount++
		}
	}
	for _, favorite := range post.Favorites {
		if favorite.ActorID == post.AuthorID || !inScoreWindow(favorite.SavedAt, T, policy) {
			continue
		}
		if add(policy.Favorite, favorite.ActorID, favorite.SavedAt) {
			favCount++
		}
	}
	earliest := make(map[string]time.Time)
	for _, comment := range post.Comments {
		if comment.ActorID == post.AuthorID || comment.Deleted || comment.ModerationHidden {
			continue
		}
		if comment.RootID != "" {
			if root, ok := post.CommentStates[comment.RootID]; ok && (root.Deleted || root.ModerationHidden) {
				continue
			}
		}
		if !inScoreWindow(comment.TerminalAt, T, policy) {
			continue
		}
		if current, ok := earliest[comment.ActorID]; !ok || comment.TerminalAt.Before(current) {
			earliest[comment.ActorID] = comment.TerminalAt
		}
	}
	for actor, at := range earliest {
		if add(policy.Discussion, actor, at) {
			commentCount++
		}
	}
	n := likeCount + favCount + commentCount
	if n == 0 {
		return ScoreResult{}, false
	}
	var score *big.Rat
	if policy.Compression == "ln" {
		wf, _ := w.Float64()
		value := math.Log1p(wf) * float64(n) / float64(n+policy.SmoothingK)
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return ScoreResult{}, false
		}
		score = new(big.Rat).SetFloat64(value)
	} else {
		score = new(big.Rat).Mul(w, big.NewRat(int64(n), int64(n+policy.SmoothingK)))
	}
	return ScoreResult{
		HotScore:     score.FloatString(8),
		LikeCount:    likeCount,
		FavCount:     favCount,
		CommentCount: commentCount,
	}, true
}

// RankPosts mirrors scoreSQL's per-channel and merged "all" candidate ranking.
func RankPosts(posts []Post, accounts map[string]Account, T time.Time, policy Policy) ([]Ranked, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	type scoredPost struct {
		post  Post
		score *big.Rat
		res   ScoreResult
	}
	byChannel := make(map[string][]scoredPost)
	for _, post := range posts {
		res, ok := ScorePost(post, accounts, T, policy)
		if !ok {
			continue
		}
		score, ok := new(big.Rat).SetString(res.HotScore)
		if !ok {
			return nil, fmt.Errorf("invalid reference score %q", res.HotScore)
		}
		byChannel[post.ChannelID] = append(byChannel[post.ChannelID], scoredPost{post: post, score: score, res: res})
	}
	less := func(a, b scoredPost) bool {
		if cmp := a.score.Cmp(b.score); cmp != 0 {
			return cmp > 0
		}
		if !a.post.PublishedAt.Equal(b.post.PublishedAt) {
			return a.post.PublishedAt.Before(b.post.PublishedAt)
		}
		return a.post.PostID < b.post.PostID
	}
	channels := make([]string, 0, len(byChannel))
	for channel := range byChannel {
		channels = append(channels, channel)
	}
	sort.Strings(channels)
	ranked := make([]Ranked, 0)
	all := make([]scoredPost, 0)
	for _, channel := range channels {
		list := byChannel[channel]
		sort.Slice(list, func(i, j int) bool { return less(list[i], list[j]) })
		if len(list) > policy.CandidateLimit {
			list = list[:policy.CandidateLimit]
		}
		for i, item := range list {
			ranked = append(ranked, Ranked{
				ChannelID: channel, Rank: i + 1, PostID: item.post.PostID, HotScore: item.res.HotScore,
				LikeCount: item.res.LikeCount, FavCount: item.res.FavCount, CommentCount: item.res.CommentCount,
			})
			all = append(all, item)
		}
	}
	sort.Slice(all, func(i, j int) bool { return less(all[i], all[j]) })
	if len(all) > policy.CandidateLimit {
		all = all[:policy.CandidateLimit]
	}
	for i, item := range all {
		ranked = append(ranked, Ranked{
			ChannelID: "all", Rank: i + 1, PostID: item.post.PostID, HotScore: item.res.HotScore,
			LikeCount: item.res.LikeCount, FavCount: item.res.FavCount, CommentCount: item.res.CommentCount,
		})
	}
	return ranked, nil
}

func inScoreWindow(at, T time.Time, policy Policy) bool {
	return at.After(T.Add(-time.Duration(policy.WindowHours)*time.Hour)) && !at.After(T)
}

// accountWeightAt returns nil for an active ban, the new-account weight for a
// recent registration, and 1 otherwise.
func accountWeightAt(account Account, T time.Time, policy Policy) *big.Rat {
	if account.BanState == "BANNED" && (account.BanEndsAt.IsZero() || account.BanEndsAt.After(T)) {
		return nil
	}
	cutoff := T.Add(-time.Duration(policy.NewAccountDays) * 24 * time.Hour)
	if !account.RegisteredAt.IsZero() && account.RegisteredAt.After(cutoff) {
		text := strconv.FormatFloat(policy.NewAccountWeight, 'f', -1, 64)
		if weight, ok := new(big.Rat).SetString(text); ok {
			return weight
		}
	}
	return big.NewRat(1, 1)
}

func decayAt(at, T time.Time, halfLifeHours int) *big.Rat {
	age := T.Sub(at)
	if age <= 0 {
		return big.NewRat(1, 1)
	}
	halfLife := time.Duration(halfLifeHours) * time.Hour
	if age%halfLife == 0 {
		exponent := uint(age / halfLife)
		denominator := new(big.Int).Lsh(big.NewInt(1), exponent)
		return new(big.Rat).SetFrac(big.NewInt(1), denominator)
	}
	seconds := float64(age) / float64(time.Second)
	halfLifeSeconds := float64(halfLifeHours) * 3600
	return new(big.Rat).SetFloat64(math.Pow(2, -seconds/halfLifeSeconds))
}
