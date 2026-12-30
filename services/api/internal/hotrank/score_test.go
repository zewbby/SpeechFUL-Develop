package hotrank

import (
	"errors"
	"math"
	"testing"
	"time"
)

var goldenT = time.Unix(1798656000, 0).UTC()

func oldAccount(id string) Account {
	return Account{ID: id, RegisteredAt: goldenT.Add(-30 * 24 * time.Hour)}
}

func goldenAccounts(ids ...string) map[string]Account {
	accounts := map[string]Account{"author": oldAccount("author")}
	for _, id := range ids {
		accounts[id] = oldAccount(id)
	}
	return accounts
}

func goldenPost(id, channel string) Post {
	return Post{
		PostID:      id,
		ChannelID:   channel,
		AuthorID:    "author",
		PublishedAt: goldenT.Add(-2 * time.Hour),
		Visibility:  "PUBLISHED",
	}
}

func assertScore(t *testing.T, post Post, accounts map[string]Account, policy Policy, want ScoreResult, wantOK bool) {
	t.Helper()
	got, ok := ScorePost(post, accounts, goldenT, policy)
	if ok != wantOK || got != want {
		t.Fatalf("ScorePost() = (%+v, %v), want (%+v, %v)", got, ok, want, wantOK)
	}
}

func TestScorePostGoldenCases(t *testing.T) {
	t.Run("one_like_at_T", func(t *testing.T) {
		// W = 1 * 1 * 2^0 = 1; n = 1; S = 1 * 1 / 21 = 0.0476190476.
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "a1", LikedAt: goldenT}}
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(),
			ScoreResult{HotScore: "0.04761905", LikeCount: 1}, true)
	})
	t.Run("three_favorites_at_T_minus_48h", func(t *testing.T) {
		// Each favorite = 2 * 2^(-48/48) = 1; W = 3; n = 3; S = 3 * 3 / 23 = 0.3913043478.
		post := goldenPost("p", "chan")
		post.PublishedAt = goldenT.Add(-72 * time.Hour)
		at := goldenT.Add(-48 * time.Hour)
		post.Favorites = []Favorite{
			{ActorID: "a1", SavedAt: at},
			{ActorID: "a2", SavedAt: at},
			{ActorID: "a3", SavedAt: at},
		}
		assertScore(t, post, goldenAccounts("a1", "a2", "a3"), DefaultPolicy(),
			ScoreResult{HotScore: "0.39130435", FavCount: 3}, true)
	})
	t.Run("duplicate_commenter_counted_once_at_earliest_time", func(t *testing.T) {
		// One commenter at T-48h and T-1h counts once at T-48h: W = 3 * 2^(-1) = 1.5;
		// n = 1; S = 1.5 / 21 = 0.0714285714.
		post := goldenPost("p", "chan")
		post.PublishedAt = goldenT.Add(-72 * time.Hour)
		post.Comments = []Comment{
			{ID: "c1", ActorID: "a1", TerminalAt: goldenT.Add(-48 * time.Hour)},
			{ID: "c2", ActorID: "a1", TerminalAt: goldenT.Add(-1 * time.Hour)},
		}
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(),
			ScoreResult{HotScore: "0.07142857", CommentCount: 1}, true)
	})
	t.Run("new_account_weight_0_3", func(t *testing.T) {
		// W = 1 * 0.3 * 2^0 = 0.3; n = 1; S = 0.3 / 21 = 0.0142857143.
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "new", LikedAt: goldenT}}
		accounts := goldenAccounts()
		accounts["new"] = Account{ID: "new", RegisteredAt: goldenT.Add(-time.Hour)}
		assertScore(t, post, accounts, DefaultPolicy(),
			ScoreResult{HotScore: "0.01428571", LikeCount: 1}, true)
	})
	t.Run("new_account_weight_boundary", func(t *testing.T) {
		policy := DefaultPolicy()
		accounts := goldenAccounts()
		accounts["inside"] = Account{ID: "inside", RegisteredAt: goldenT.Add(-7*24*time.Hour + time.Second)}
		accounts["edge"] = Account{ID: "edge", RegisteredAt: goldenT.Add(-7 * 24 * time.Hour)}
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "inside", LikedAt: goldenT}}
		assertScore(t, post, accounts, policy, ScoreResult{HotScore: "0.01428571", LikeCount: 1}, true)
		post.Likes = []Like{{ActorID: "edge", LikedAt: goldenT}}
		assertScore(t, post, accounts, policy, ScoreResult{HotScore: "0.04761905", LikeCount: 1}, true)
	})
	t.Run("new_account_weight_applies_to_favorite", func(t *testing.T) {
		// W = 2 * 0.3 = 0.6; S = 0.6 / 21 = 0.0285714286.
		post := goldenPost("p", "chan")
		post.Favorites = []Favorite{{ActorID: "new", SavedAt: goldenT}}
		accounts := goldenAccounts()
		accounts["new"] = Account{ID: "new", RegisteredAt: goldenT.Add(-time.Hour)}
		assertScore(t, post, accounts, DefaultPolicy(),
			ScoreResult{HotScore: "0.02857143", FavCount: 1}, true)
	})
	t.Run("self_interactions_excluded", func(t *testing.T) {
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "author", LikedAt: goldenT}}
		post.Favorites = []Favorite{{ActorID: "author", SavedAt: goldenT}}
		post.Comments = []Comment{{ID: "c1", ActorID: "author", TerminalAt: goldenT}}
		assertScore(t, post, goldenAccounts(), DefaultPolicy(), ScoreResult{}, false)

		post.Likes = append(post.Likes, Like{ActorID: "a1", LikedAt: goldenT})
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(),
			ScoreResult{HotScore: "0.04761905", LikeCount: 1}, true)
	})
	t.Run("banned_accounts_excluded", func(t *testing.T) {
		// a1 permanent ban and a2 ban ending after T are excluded; a3 ending
		// exactly at T and a4 already expired are included. W = 2; n = 2;
		// S = 2 * 2 / 22 = 0.1818181818.
		post := goldenPost("p", "chan")
		post.Likes = []Like{
			{ActorID: "a1", LikedAt: goldenT},
			{ActorID: "a2", LikedAt: goldenT},
			{ActorID: "a3", LikedAt: goldenT},
			{ActorID: "a4", LikedAt: goldenT},
		}
		accounts := goldenAccounts("a1", "a2", "a3", "a4")
		accounts["a1"] = Account{ID: "a1", BanState: "BANNED", RegisteredAt: goldenT.Add(-30 * 24 * time.Hour)}
		accounts["a2"] = Account{ID: "a2", BanState: "BANNED", BanEndsAt: goldenT.Add(time.Hour), RegisteredAt: goldenT.Add(-30 * 24 * time.Hour)}
		accounts["a3"] = Account{ID: "a3", BanState: "BANNED", BanEndsAt: goldenT, RegisteredAt: goldenT.Add(-30 * 24 * time.Hour)}
		accounts["a4"] = Account{ID: "a4", BanState: "BANNED", BanEndsAt: goldenT.Add(-time.Hour), RegisteredAt: goldenT.Add(-30 * 24 * time.Hour)}
		assertScore(t, post, accounts, DefaultPolicy(),
			ScoreResult{HotScore: "0.18181818", LikeCount: 2}, true)

		for _, id := range []string{"a3", "a4"} {
			account := accounts[id]
			account.BanEndsAt = goldenT.Add(time.Minute)
			accounts[id] = account
		}
		assertScore(t, post, accounts, DefaultPolicy(), ScoreResult{}, false)
	})
	t.Run("compression_ln", func(t *testing.T) {
		// W = 1; S = ln(2) * 1 / 21 = 0.0330070086.
		policy := DefaultPolicy()
		policy.Compression = "ln"
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "a1", LikedAt: goldenT}}
		assertScore(t, post, goldenAccounts("a1"), policy,
			ScoreResult{HotScore: "0.03300701", LikeCount: 1}, true)
	})
	t.Run("smoothing_k", func(t *testing.T) {
		post := goldenPost("p", "chan")
		post.Likes = []Like{{ActorID: "a1", LikedAt: goldenT}}
		accounts := goldenAccounts("a1")

		policy := DefaultPolicy()
		policy.SmoothingK = 0
		assertScore(t, post, accounts, policy, ScoreResult{HotScore: "1.00000000", LikeCount: 1}, true)

		policy.SmoothingK = 40
		assertScore(t, post, accounts, policy, ScoreResult{HotScore: "0.02439024", LikeCount: 1}, true)
	})
	t.Run("window_boundaries", func(t *testing.T) {
		// Published exactly at T-168h is outside the open lower bound.
		post := goldenPost("p", "chan")
		post.PublishedAt = goldenT.Add(-168 * time.Hour)
		post.Likes = []Like{{ActorID: "a1", LikedAt: goldenT}}
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(), ScoreResult{}, false)

		// Published one second inside the window is a candidate.
		post.PublishedAt = goldenT.Add(-168*time.Hour + time.Second)
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(),
			ScoreResult{HotScore: "0.04761905", LikeCount: 1}, true)

		// Like at T-168h and T+1s excluded; T-144h (2^-3 = 1/8) and T included:
		// W = 1.125; n = 2; S = (9/8) * 2/22 = 9/88 = 0.1022727273.
		post = goldenPost("p", "chan")
		post.Likes = []Like{
			{ActorID: "a1", LikedAt: goldenT.Add(-168 * time.Hour)},
			{ActorID: "a2", LikedAt: goldenT.Add(-144 * time.Hour)},
			{ActorID: "a3", LikedAt: goldenT},
			{ActorID: "a4", LikedAt: goldenT.Add(time.Second)},
		}
		assertScore(t, post, goldenAccounts("a1", "a2", "a3", "a4"), DefaultPolicy(),
			ScoreResult{HotScore: "0.10227273", LikeCount: 2}, true)

		// NULL liked_at decays from published_at: age 48h -> 2^-1 = 0.5;
		// S = 0.5 / 21 = 0.0238095238.
		post = goldenPost("p", "chan")
		post.PublishedAt = goldenT.Add(-48 * time.Hour)
		post.Likes = []Like{{ActorID: "a1"}}
		assertScore(t, post, goldenAccounts("a1"), DefaultPolicy(),
			ScoreResult{HotScore: "0.02380952", LikeCount: 1}, true)
	})
	t.Run("moderation_and_content_filters", func(t *testing.T) {
		base := goldenPost("p", "chan")
		base.Likes = []Like{{ActorID: "a1", LikedAt: goldenT}}
		for name, mutate := range map[string]func(*Post){
			"hidden_post":     func(p *Post) { p.ModerationHidden = true },
			"deleted_post":    func(p *Post) { p.Deleted = true },
			"erased_body":     func(p *Post) { p.BodyErased = true },
			"unpublished":     func(p *Post) { p.Visibility = "DELETED" },
			"outside_publish": func(p *Post) { p.PublishedAt = goldenT.Add(time.Second) },
		} {
			post := base
			mutate(&post)
			if _, ok := ScorePost(post, goldenAccounts("a1"), goldenT, DefaultPolicy()); ok {
				t.Fatalf("%s post was scored", name)
			}
		}
		post := goldenPost("p", "chan")
		post.PublishedAt = goldenT.Add(-72 * time.Hour)
		post.CommentStates = map[string]CommentState{"root-hidden": {ModerationHidden: true}}
		post.Comments = []Comment{
			{ID: "c1", ActorID: "a1", TerminalAt: goldenT, RootID: "root-hidden"},
			{ID: "c2", ActorID: "a2", TerminalAt: goldenT, Deleted: true},
			{ID: "c3", ActorID: "a3", TerminalAt: goldenT, ModerationHidden: true},
			{ID: "c4", ActorID: "a4", TerminalAt: goldenT},
		}
		// Only a4 counts: W = 3; S = 3 / 21 = 0.1428571429.
		assertScore(t, post, goldenAccounts("a1", "a2", "a3", "a4"), DefaultPolicy(),
			ScoreResult{HotScore: "0.14285714", CommentCount: 1}, true)
	})
}

func TestRankPostsTieBreakAndAllMerge(t *testing.T) {
	policy := DefaultPolicy()
	policy.CandidateLimit = 2
	accounts := goldenAccounts("a1", "a2", "a3")
	post := func(id, channel string, published time.Time, likes ...string) Post {
		p := goldenPost(id, channel)
		p.PublishedAt = published
		for _, actor := range likes {
			p.Likes = append(p.Likes, Like{ActorID: actor, LikedAt: goldenT})
		}
		return p
	}
	posts := []Post{
		post("00000000-0000-4000-8000-000000000001", "chan-1", goldenT.Add(-3*time.Hour), "a1"),
		post("00000000-0000-4000-8000-000000000003", "chan-1", goldenT.Add(-1*time.Hour), "a2"),
		post("00000000-0000-4000-8000-000000000002", "chan-1", goldenT.Add(-1*time.Hour), "a3"),
		post("00000000-0000-4000-8000-000000000004", "chan-2", goldenT.Add(-2*time.Hour), "a1", "a2"),
	}
	ranked, err := RankPosts(posts, accounts, goldenT, policy)
	if err != nil {
		t.Fatal(err)
	}
	byChannel := make(map[string][]Ranked)
	for _, item := range ranked {
		byChannel[item.ChannelID] = append(byChannel[item.ChannelID], item)
	}
	want := map[string][]string{
		"chan-1": {
			"00000000-0000-4000-8000-000000000001",
			"00000000-0000-4000-8000-000000000002",
		},
		"chan-2": {"00000000-0000-4000-8000-000000000004"},
		"all": {
			"00000000-0000-4000-8000-000000000004",
			"00000000-0000-4000-8000-000000000001",
		},
	}
	for channel, ids := range want {
		items := byChannel[channel]
		if len(items) != len(ids) {
			t.Fatalf("%s has %d items, want %d: %+v", channel, len(items), len(ids), items)
		}
		for i, id := range ids {
			if items[i].Rank != i+1 || items[i].PostID != id {
				t.Fatalf("%s rank %d = (%d,%s), want (%d,%s)", channel, i+1, items[i].Rank, items[i].PostID, i+1, id)
			}
		}
	}
	if byChannel["all"][0].HotScore != "0.18181818" || byChannel["all"][1].HotScore != "0.04761905" {
		t.Fatalf("unexpected all scores: %+v", byChannel["all"])
	}
	if len(byChannel["chan-1"]) != 2 {
		t.Fatal("candidate limit not applied per channel")
	}
}

func TestRankPostsRejectsInvalidPolicy(t *testing.T) {
	policy := DefaultPolicy()
	policy.Compression = "gzip"
	if _, err := RankPosts(nil, nil, goldenT, policy); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("RankPosts() error = %v, want ErrInvalidPolicy", err)
	}
}

func TestDecayNonIntegerHalfLife(t *testing.T) {
	// T-24h with a 48h half-life is 2^-0.5; verify the fallback matches math.Pow.
	at := goldenT.Add(-24 * time.Hour)
	got, _ := decayAt(at, goldenT, 48).Float64()
	want := math.Pow(2, -0.5)
	if math.Abs(got-want) > 1e-15 {
		t.Fatalf("decay = %v, want %v", got, want)
	}
}
