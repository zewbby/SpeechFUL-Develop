package authprivacy

import (
	"context"
	"strings"
	"testing"
)

func TestPhase3FeedbackOpsRetentionCleanupPostgres(t *testing.T) {
	l := newPostLab(t)
	ctx := context.Background()
	// Seed anonymized events, UTC-day trends and candidates spanning the
	// retention boundary. Only hash/term aggregate rows exist here.
	oldHash := strings.Repeat("a", 64)
	newHash := strings.Repeat("b", 64)
	oldHash2 := strings.Repeat("c", 64)
	oldHash3 := strings.Repeat("d", 64)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_feedback_events(event_type,query_sha256,query_len,created_at)
VALUES('search',$1,4,now()-interval '40 days'),('search',$2,4,now()-interval '5 days')`, oldHash, newHash)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_query_trends(query_sha256,term,day,search_count,zero_count,research_count,page_count)
VALUES($1,'旧查询',(now() AT TIME ZONE 'UTC')::date - 45,3,1,0,0),
      ($2,'新查询',(now() AT TIME ZONE 'UTC')::date - 5,2,0,0,0)`, oldHash, newHash)
	mustExec(t, l.cp, `INSERT INTO c_posts.post_search_query_candidates(query_sha256,term,total_count,status,reviewed_at,last_seen_at)
VALUES($1,'旧待审',2,'pending',NULL,now()-interval '40 days'),
      ($2,'旧已发布',2,'published',now()-interval '40 days',now()-interval '40 days'),
      ($3,'旧已拒绝',2,'rejected',now()-interval '40 days',now()-interval '40 days'),
      ($4,'新待审',2,'pending',NULL,now()-interval '5 days')`, oldHash, oldHash2, oldHash3, newHash)
	deleted, err := l.c.PruneSearchFeedback(ctx, 30)
	if err != nil {
		t.Fatal(err)
	}
	if deleted < 5 {
		t.Fatalf("prune deleted=%d want>=5", deleted)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE query_sha256=$1`, oldHash); n != 0 {
		t.Fatalf("old feedback event retained: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_feedback_events WHERE query_sha256=$1`, newHash); n != 1 {
		t.Fatalf("recent feedback event removed: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_trends WHERE term='旧查询'`); n != 0 {
		t.Fatalf("old query trend retained: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_trends WHERE term='新查询'`); n != 1 {
		t.Fatalf("recent query trend removed: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_candidates WHERE query_sha256 IN ($1,$2,$3)`, oldHash, oldHash2, oldHash3); n != 0 {
		t.Fatalf("old query candidates retained: %d", n)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_query_candidates WHERE query_sha256=$1`, newHash); n != 1 {
		t.Fatalf("recent query candidate removed: %d", n)
	}
	// Second run is idempotent.
	if again, err := l.c.PruneSearchFeedback(ctx, 30); err != nil || again != 0 {
		t.Fatalf("second prune deleted=%d err=%v", again, err)
	}
}
