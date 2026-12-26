package authprivacy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func TestPhase2Round3PinyinInitialsRecallAndIndexPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_r3_initials_owner")
	reader := sessionTestAccount(t, l, "p2_r3_initials_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "首字母作者").IdentityID
	lamp := phase2Publish(t, l, owner.SessionToken, identity, channels[0],
		"宿舍台灯", "宿舍护眼台灯，三档调光", []string{"宿舍", "台灯"})
	processAllVectors(t, l)

	if n := count(t, l.cp, `SELECT count(*) FROM pg_indexes WHERE schemaname='c_posts' AND indexname='post_search_alias_documents_initials_trgm_idx'`); n != 1 {
		t.Fatalf("initials GIN trigram index missing: %d", n)
	}
	var titleInit, bodyInit, tagsInit string
	if err := l.cp.QueryRow(ctx, `SELECT title_initials,body_initials,tags_initials FROM c_posts.post_search_alias_documents WHERE post_id=$1`, lamp).
		Scan(&titleInit, &bodyInit, &tagsInit); err != nil {
		t.Fatal(err)
	}
	for label, value := range map[string]string{"title": titleInit, "body": bodyInit, "tags": tagsInit} {
		if !utf8.ValidString(value) || strings.ContainsRune(value, utf8.RuneError) {
			t.Fatalf("%s initials contain invalid rune/U+FFFD: %q", label, value)
		}
	}
	if !strings.Contains(titleInit, "sstd") && !strings.Contains(tagsInit, "sstd") {
		t.Fatalf("initials projection missing sstd: title=%q tags=%q", titleInit, tagsInit)
	}

	for _, kw := range []string{"sstd", "sushe taideng"} {
		page, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: kw, Limit: 10})
		if indexOfID(page.Items, lamp) < 0 {
			t.Fatalf("pinyin query %q did not recall initials document: %+v", kw, page.Items)
		}
		for _, item := range page.Items {
			if strings.ContainsRune(item.Title, utf8.RuneError) {
				t.Fatalf("projection contains U+FFFD for %q: %+v", kw, item)
			}
		}
	}
}

func TestPhase2Round3ExperimentRollbackAndGroupedClicksPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	cfg.FeedbackEnabled = true
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_r3_exp_owner")
	// Deterministically pick accounts in the 50% treatment and control buckets
	// for experiment name p2-r3-exp.
	bucket := func(accountID string) int {
		sum := sha256.Sum256([]byte("HNUHOLE/SEARCH-EXPERIMENT/V1\x00p2-r3-exp\x00" + accountID))
		return (int(sum[0])<<8 | int(sum[1])) % 100
	}
	var treatment, control SignupResult
	for i := 0; i < 64 && (treatment.AccountID == uuid.Nil || control.AccountID == uuid.Nil); i++ {
		candidate := sessionTestAccount(t, l, fmt.Sprintf("p2_r3_exp_bucket_%d", i))
		if bucket(candidate.AccountID.String()) < 50 {
			if treatment.AccountID == uuid.Nil {
				treatment = candidate
			}
		} else if control.AccountID == uuid.Nil {
			control = candidate
		}
	}
	if treatment.AccountID == uuid.Nil || control.AccountID == uuid.Nil {
		t.Fatal("could not find treatment/control accounts for 50% bucket")
	}
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "实验作者").IdentityID
	var firstLamp string
	for i := 0; i < 4; i++ {
		id := phase2Publish(t, l, owner.SessionToken, identity, channels[i%len(channels)],
			"台灯实验"+string(rune('A'+i)), "台灯测试内容", []string{"台灯"})
		if i == 0 {
			firstLamp = id
		}
	}
	processAllVectors(t, l)
	admin := moderationActor(t, l, "p2_r3_exp_admin", "ADMIN")

	// Enabled experiment: whitelist treatment account, deterministic control for
	// the other account. Treatment gets understanding suggestion; control keeps
	// phase-one behavior.
	if _, err := l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, true, 50, nil, "p2-r3-exp"); err != nil {
		t.Fatal(err)
	}
	tPage, _ := searchPage(t, l, treatment.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if tPage.Suggestion == "" {
		t.Fatalf("treatment account missing phase-two suggestion: %+v", tPage)
	}
	cPage, _ := searchPage(t, l, control.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if cPage.Suggestion != "" {
		t.Fatalf("control account unexpectedly ran phase-two suggestion: %q", cPage.Suggestion)
	}

	// Explicit click feedback must carry the account's active experiment group
	// so dashboard per-group click rate is meaningful.
	pos := 0
	hash := sha256.Sum256([]byte(searchrelevance.NormalizeQuery("台登")))
	queryHash := hex.EncodeToString(hash[:])
	if _, err := l.c.RecordSearchFeedback(ctx, treatment.SessionToken, SearchFeedbackInput{
		Event: "click", Keyword: "台登", PostID: firstLamp, Position: &pos,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.c.RecordSearchFeedback(ctx, control.SessionToken, SearchFeedbackInput{
		Event: "click", Keyword: "台登", PostID: firstLamp, Position: &pos,
	}); err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{"treatment", "control"} {
		if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events
 WHERE event_type='click' AND query_sha256=$1 AND experiment_group=$2`, queryHash, group); n != 1 {
			t.Fatalf("click feedback missing for group %s: %d", group, n)
		}
		if n := waitForCount(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events
 WHERE event_type='search' AND query_sha256=$1 AND experiment_group=$2`, 1, queryHash, group); n < 1 {
			t.Fatalf("search feedback missing for group %s: %d", group, n)
		}
	}
	metricsResp, err := l.c.ReadSearchAdminMetrics(ctx, admin.SessionToken)
	if err != nil {
		t.Fatal(err)
	}
	adminMetrics, ok := metricsResp.Value.(SearchAdminMetrics)
	if !ok {
		t.Fatalf("admin metrics type: %T", metricsResp.Value)
	}
	for _, group := range []string{"treatment", "control"} {
		gm, ok := adminMetrics.ExperimentGroups[group]
		if !ok || gm.Clicks < 1 || gm.Searches < 1 || gm.ClickRate <= 0 {
			t.Fatalf("grouped click metrics missing for %s: %+v", group, adminMetrics.ExperimentGroups)
		}
	}

	// Cursor created while treatment is active becomes invalid after rollback.
	page1, _ := searchPage(t, l, treatment.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 1})
	if page1.NextCursor == nil {
		t.Fatalf("missing treatment cursor: %+v", page1)
	}
	treatmentCursor := *page1.NextCursor
	beforeRollback, _ := l.c.SearchMetricsSnapshot()
	if _, err := l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, false, 0, nil, "p2-r3-exp"); err != nil {
		t.Fatal(err)
	}
	// Explicit enabled=false rolls all accounts back to phase-one hybrid/control.
	rolled, _ := searchPage(t, l, treatment.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if rolled.Suggestion != "" {
		t.Fatalf("rollback still ran phase-two suggestion: %q", rolled.Suggestion)
	}
	rolledControl, _ := searchPage(t, l, control.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if rolledControl.Suggestion != "" {
		t.Fatalf("rollback control account ran phase-two suggestion: %q", rolledControl.Suggestion)
	}
	debugResp, err := l.c.DebugSearch(ctx, admin.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 5}, "hybrid")
	if err != nil {
		t.Fatal(err)
	}
	debug, ok := debugResp.Value.(*HybridSearchDebug)
	if !ok || debug.Route != "" || debug.RerankUsed {
		t.Fatalf("rollback did not use phase-one hybrid: %#v", debugResp.Value)
	}
	afterRollback, _ := l.c.SearchMetricsSnapshot()
	if afterRollback.ExperimentCounts["control"] <= beforeRollback.ExperimentCounts["control"] {
		t.Fatalf("rollback did not record control behavior: before=%+v after=%+v", beforeRollback.ExperimentCounts, afterRollback.ExperimentCounts)
	}
	if _, err := l.c.SearchPosts(ctx, treatment.SessionToken, posts.SearchQuery{
		Keyword: "台灯", Limit: 1, Cursor: treatmentCursor,
	}); !errors.Is(err, posts.ErrCursorInvalid) {
		t.Fatalf("old treatment cursor after rollback got %v want CURSOR_INVALID", err)
	}
	// Re-enabling with 100% treatment restores phase-two behavior.
	if _, err := l.c.SetSearchExperimentAudited(ctx, admin.SessionToken, true, 50, nil, "p2-r3-exp"); err != nil {
		t.Fatal(err)
	}
	restored, _ := searchPage(t, l, treatment.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if restored.Suggestion == "" {
		t.Fatalf("re-enabled treatment did not restore phase-two suggestion: %+v", restored)
	}
	restoredControl, _ := searchPage(t, l, control.SessionToken, posts.SearchQuery{Keyword: "台登", Limit: 10, IncludeSuggestion: true})
	if restoredControl.Suggestion != "" {
		t.Fatalf("re-enabled control unexpectedly ran phase-two suggestion: %q", restoredControl.Suggestion)
	}
}

func TestPhase2Round3FeedbackDisabledGatePostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	cfg := phase2LabConfig()
	cfg.FeedbackEnabled = false
	enableSearchLab(t, l, cfg, nil)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p2_r3_fb_owner")
	reader := sessionTestAccount(t, l, "p2_r3_fb_reader")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "反馈作者").IdentityID
	lamp := phase2Publish(t, l, owner.SessionToken, identity, channels[0], "台灯反馈", "台灯内容", []string{"台灯"})
	processAllVectors(t, l)
	pos := 0
	_, err = l.c.RecordSearchFeedback(ctx, reader.SessionToken, SearchFeedbackInput{
		Event: "click", Keyword: "台灯", PostID: lamp, Position: &pos,
	})
	var postErr *PostError
	if !errors.As(err, &postErr) || postErr.Code != "SEARCH_FEEDBACK_DISABLED" || postErr.Status != 409 {
		t.Fatalf("feedback disabled error = %v want PostError 409 SEARCH_FEEDBACK_DISABLED", err)
	}
	// Search itself still works and writes no feedback rows while disabled.
	_, _ = searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "台灯", Limit: 10})
	time.Sleep(100 * time.Millisecond)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events`); n != 0 {
		t.Fatalf("feedback disabled wrote %d rows", n)
	}
}
