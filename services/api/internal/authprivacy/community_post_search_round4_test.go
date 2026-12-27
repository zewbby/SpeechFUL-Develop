package authprivacy

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
)

func TestPhase2Round4MultiContentGroupCoverageSQLPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	// Keep the semantic route empty so the assertion exercises the SQL
	// supplemental-recall path, including its dictionary group-coverage gate.
	cfg.MaxCosineDistance = 0.01
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_r4_group_owner")
	reader := sessionTestAccount(t, l, "p2_r4_group_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "多内容组作者").IdentityID
	admin := moderationActor(t, l, "p2_r4_group_admin", "ADMIN")
	enabled := true
	for _, entry := range []SearchDictionaryInput{
		{Action: "upsert", EntryID: "math", Standard: "高等数学", Aliases: []string{"高数", "微积分", "高数教材"}, Category: "学习", Enabled: &enabled},
		{Action: "upsert", EntryID: "textbook", Standard: "教材", Aliases: []string{"课本", "书本", "教科书"}, Category: "学习", Enabled: &enabled},
	} {
		if _, err := l.c.ManageSearchDictionary(ctx, admin.SessionToken, entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.c.ManageSearchDictionary(ctx, admin.SessionToken, SearchDictionaryInput{Action: "publish", Description: "round4 content group projection"}); err != nil {
		t.Fatal(err)
	}
	target := phase2Publish(t, l, owner.SessionToken, identity, channels[0],
		"高等数学 教材", "九成新，无笔记", []string{"教材"})
	weak := phase2Publish(t, l, owner.SessionToken, identity, channels[0],
		"高数 高等数学 微积分", "九成新，无笔记", []string{"学习"})
	processAllVectors(t, l)
	if err := l.c.RefreshSearchAliasDocuments(ctx, 20); err != nil {
		t.Fatal(err)
	}

	var aliasText, visible string
	if err := l.cp.QueryRow(ctx, `SELECT alias_text FROM c_posts.post_search_alias_documents WHERE post_id=$1`, weak).Scan(&aliasText); err != nil {
		t.Fatal(err)
	}
	// The single-group document mentions several aliases of one dictionary
	// entry, so alias_text/alias_hits grow through alias expansion even though
	// the second content group (教材) is absent from visible fields. The SQL
	// group gate must reject it.
	for _, alias := range []string{"高数", "高等数学", "微积分"} {
		if !strings.Contains(aliasText, alias) {
			t.Fatalf("weak alias projection missing expanded alias %q: %q", alias, aliasText)
		}
	}
	if err := l.cp.QueryRow(ctx, `SELECT title_norm || ' ' || body_norm || ' ' || array_to_string(tags_norm, ' ') FROM c_posts.post_search_documents WHERE post_id=$1`, weak).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	for _, term := range []string{"教材", "课本", "书本", "教科书"} {
		if strings.Contains(visible, term) {
			t.Fatalf("weak visible fields unexpectedly contain textbook-group term %q: %q", term, visible)
		}
	}

	for _, keyword := range []string{"高数 教材", "求购 高数 教材"} {
		page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: keyword, Limit: 10})
		if indexOfID(page.Items, target) < 0 {
			t.Fatalf("query %q did not recall group-covered target %s: %+v", keyword, target, page.Items)
		}
		if indexOfID(page.Items, weak) >= 0 {
			t.Fatalf("query %q admitted single-group weak post %s: %+v", keyword, weak, page.Items)
		}
	}
}
