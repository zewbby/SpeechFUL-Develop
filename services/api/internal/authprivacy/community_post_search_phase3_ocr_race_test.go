package authprivacy

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func TestPhase3OCRManualCorrectionAndLeaseTokenRacePostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	fakeOCR := &phase3FakeOCR{text: "初始OCR文本"}
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		OCRSearchEnabled: true,
	}
	phase3EnableSearch(t, l, cfg, fakeOCR)
	phase3WithImages(t, l)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p3or_owner")
	admin := moderationActor(t, l, "p3or_admin", "ADMIN")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "OCR竞态作者").IdentityID
	post := phase3PublishImagePost(t, l, owner.SessionToken, identity, channels[0], "OCR并发测试", "正文", nil, []byte("ocr-race-image"))

	if processed := l.c.ProcessSearchOCRBatch(ctx, "initial-worker", 10); processed != 1 {
		t.Fatalf("initial OCR processed=%d", processed)
	}
	var contentVersionID string
	var digest []byte
	if err := l.cp.QueryRow(ctx, `SELECT content_version_id::text,source_digest FROM c_posts.post_search_ocr_documents WHERE post_id=$1`, post).Scan(&contentVersionID, &digest); err != nil {
		t.Fatal(err)
	}
	// Queue a reprocess task and simulate an in-flight worker lease, then
	// manually correct the document. Correction must cancel the task and a
	// later stale commit must not overwrite the manual text.
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "reprocess", PostID: post, ContentVersionID: contentVersionID, OCRVersion: "v1",
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `UPDATE c_posts.post_search_ocr_tasks SET state='processing',attempts=1,lease_owner='inflight-worker',lease_expires_at=now()+interval '1 minute'
WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID)
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "correct", PostID: post, ContentVersionID: contentVersionID, Text: "人工修正文本",
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID); n != 0 {
		t.Fatalf("manual correction did not cancel reprocess tasks: %d", n)
	}
	var text string
	var manual bool
	if err := l.cp.QueryRow(ctx, `SELECT text_content,manually_corrected FROM c_posts.post_search_ocr_documents WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID).Scan(&text, &manual); err != nil || text != "人工修正文本" || !manual {
		t.Fatalf("manual correction state wrong: text=%q manual=%v err=%v", text, manual, err)
	}
	var committed bool
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.commit_post_search_ocr($1::uuid,$2::uuid,'v1',$3,'过期覆盖文本','fake','chi','inflight-worker',1)`,
		post, contentVersionID, digest).Scan(&committed); err != nil || committed {
		t.Fatalf("stale OCR commit after correction accepted: committed=%v err=%v", committed, err)
	}
	if err := l.cp.QueryRow(ctx, `SELECT text_content,manually_corrected FROM c_posts.post_search_ocr_documents WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID).Scan(&text, &manual); err != nil || text != "人工修正文本" || !manual {
		t.Fatalf("stale commit overwrote correction: text=%q manual=%v err=%v", text, manual, err)
	}

	// An expired processing lease is reclaimable by a new worker attempt; the
	// old worker token is then rejected and cannot overwrite the new result.
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "reprocess", PostID: post, ContentVersionID: contentVersionID, OCRVersion: "v1",
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `UPDATE c_posts.post_search_ocr_tasks SET state='processing',attempts=1,lease_owner='old-worker',lease_expires_at=now()-interval '1 minute'
WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID)
	fakeOCR.text = "重新识别文本"
	processed, err := l.c.ProcessSearchOCRTask(ctx, "new-worker")
	if err != nil || !processed {
		t.Fatalf("reclaimed task processed=%v err=%v", processed, err)
	}
	if err := l.cp.QueryRow(ctx, `SELECT text_content,manually_corrected FROM c_posts.post_search_ocr_documents WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID).Scan(&text, &manual); err != nil || text != "重新识别文本" || manual {
		t.Fatalf("reclaimed commit wrong: text=%q manual=%v err=%v", text, manual, err)
	}
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.commit_post_search_ocr($1::uuid,$2::uuid,'v1',$3,'旧租约覆盖','fake','chi','old-worker',1)`,
		post, contentVersionID, digest).Scan(&committed); err != nil || committed {
		t.Fatalf("expired old lease commit accepted: committed=%v err=%v", committed, err)
	}

	// Wrong owner/attempt token while another active lease exists is rejected
	// without deleting or overwriting that active task/document.
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "reprocess", PostID: post, ContentVersionID: contentVersionID, OCRVersion: "v1",
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, l.cp, `UPDATE c_posts.post_search_ocr_tasks SET state='processing',attempts=1,lease_owner='active-worker',lease_expires_at=now()+interval '1 minute'
WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID)
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.commit_post_search_ocr($1::uuid,$2::uuid,'v1',$3,'错误租约覆盖','fake','chi','wrong-worker',1)`,
		post, contentVersionID, digest).Scan(&committed); err != nil || committed {
		t.Fatalf("wrong lease commit accepted: committed=%v err=%v", committed, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE post_id=$1 AND content_version_id=$2 AND state='processing' AND lease_owner='active-worker' AND attempts=1`, post, contentVersionID); n != 1 {
		t.Fatalf("wrong lease attempt disturbed active task: %d", n)
	}
	if err := l.cp.QueryRow(ctx, `SELECT c_posts.commit_post_search_ocr($1::uuid,$2::uuid,'v1',$3,'合法提交文本','fake','chi','active-worker',1)`,
		post, contentVersionID, digest).Scan(&committed); err != nil || !committed {
		t.Fatalf("active lease commit rejected: committed=%v err=%v", committed, err)
	}
	if err := l.cp.QueryRow(ctx, `SELECT text_content,manually_corrected FROM c_posts.post_search_ocr_documents WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID).Scan(&text, &manual); err != nil || text != "合法提交文本" || manual {
		t.Fatalf("active lease commit wrong: text=%q manual=%v err=%v", text, manual, err)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE post_id=$1 AND content_version_id=$2`, post, contentVersionID); n != 0 {
		t.Fatalf("active lease task not consumed: %d", n)
	}
}
