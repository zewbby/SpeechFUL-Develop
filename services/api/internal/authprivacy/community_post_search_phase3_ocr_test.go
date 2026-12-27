package authprivacy

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/posts"
	"github.com/zhubaozhenshuai666-lang/HnuHole/services/api/internal/searchrelevance"
)

func TestPhase3OCRSearchCorrectionReprocessAndInvalidationPostgres(t *testing.T) {
	l := newLab(t)
	ctx := context.Background()
	fakeOCR := &phase3FakeOCR{text: "高等数学 第七版 上册 同济大学数学系"}
	cfg := searchrelevance.Config{
		Enabled: true, RolloutPercent: 100, EmbeddingModel: "mock-model", EmbeddingDimension: 16,
		OCRSearchEnabled: true, FiltersEnabled: true,
	}
	phase3EnableSearch(t, l, cfg, fakeOCR)
	phase3WithImages(t, l)
	var err error
	if l.c, err = l.c.WithModeration(ctx); err != nil {
		t.Fatal(err)
	}
	owner := sessionTestAccount(t, l, "p3o_owner")
	reader := sessionTestAccount(t, l, "p3o_reader")
	admin := moderationActor(t, l, "p3o_admin", "ADMIN")
	channels := feedTestChannels(t, l)
	identity := identityChange(t, l.c, owner.SessionToken, "CREATE", uuid.Nil, "OCR作者").IdentityID
	post := phase3PublishImagePost(t, l, owner.SessionToken, identity, channels[0], "二手教材出", "九成新无笔记", []string{"教材"}, []byte("fake-image-ocr"))

	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_tasks WHERE post_id=$1 AND state='pending'`, post); n != 1 {
		t.Fatalf("OCR task not enqueued: %d", n)
	}
	if processed := l.c.ProcessSearchOCRBatch(ctx, "ocr-test", 10); processed != 1 {
		t.Fatalf("OCR batch processed=%d", processed)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_documents WHERE post_id=$1`, post); n != 1 {
		t.Fatalf("OCR document missing: %d", n)
	}
	before, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "同济大学", Limit: 10})
	if indexOfID(before.Items, post) < 0 {
		t.Fatalf("OCR-only match not found: %+v", before.Items)
	}
	lexicalOCR, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "同济大学", Limit: 10, Mode: "lexical", IncludeExplanation: true, IncludeReasons: true,
	})
	if idx := indexOfID(lexicalOCR.Items, post); idx < 0 || lexicalOCR.Items[idx].Explanation == nil ||
		!strings.Contains(strings.Join(lexicalOCR.Items[idx].Explanation.Reasons, ","), posts.SearchReasonOCR) {
		t.Fatalf("lexical OCR match/explanation missing: %+v", lexicalOCR.Items)
	}
	reasonPage, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{
		Keyword: "同济大学", Limit: 10, IncludeExplanation: true, IncludeReasons: true,
		Filters: posts.SearchFilters{HasImages: boolPtr(true)},
	})
	idx := indexOfID(reasonPage.Items, post)
	if idx < 0 || reasonPage.Items[idx].Explanation == nil {
		t.Fatalf("OCR explanation missing: %+v", reasonPage.Items)
	}
	ex := reasonPage.Items[idx].Explanation
	if ex.SnippetSource != posts.SearchReasonOCR || ex.OcrSnippet == "" || !strings.Contains(strings.Join(ex.Reasons, ","), posts.SearchReasonOCR) {
		t.Fatalf("OCR explanation wrong: %+v", ex)
	}
	if !strings.Contains(ex.OcrSnippet, "同济大学") {
		t.Fatalf("OCR snippet does not contain hit: %q", ex.OcrSnippet)
	}

	// Admin status/list/correct/reprocess.
	statusResp, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	status := statusResp.Value.(map[string]any)
	if status["documents"].(int64) < 1 {
		t.Fatalf("OCR status wrong: %+v", status)
	}
	listResp, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{Action: "list", PostID: post})
	if err != nil {
		t.Fatal(err)
	}
	docs := listResp.Value.(map[string]any)["documents"].([]map[string]any)
	if len(docs) != 1 || !strings.Contains(docs[0]["text"].(string), "高等数学") {
		t.Fatalf("OCR list wrong: %+v", docs)
	}
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "correct", PostID: post, ContentVersionID: docs[0]["contentVersionId"].(string), Text: "线性代数 校正内容 习题解答",
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "同济大学", Limit: 10}); indexOfID(got.Items, post) >= 0 {
		t.Fatalf("corrected OCR old text still matched: %+v", got.Items)
	}
	corrected, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "线性代数", Limit: 10})
	if indexOfID(corrected.Items, post) < 0 {
		t.Fatalf("corrected OCR text not searchable: %+v", corrected.Items)
	}
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_documents WHERE post_id=$1 AND manually_corrected AND corrected_by=$2`, post, admin.AccountID); n != 1 {
		t.Fatalf("correction not recorded: %d", n)
	}
	// File reprocess creates a task and worker restores OCR text.
	if _, err := l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{
		Action: "reprocess", PostID: post, ContentVersionID: docs[0]["contentVersionId"].(string), OCRVersion: "v1",
	}); err != nil {
		t.Fatal(err)
	}
	if processed := l.c.ProcessSearchOCRBatch(ctx, "ocr-test", 10); processed != 1 {
		t.Fatalf("reprocess OCR batch processed=%d", processed)
	}
	if after, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "同济大学", Limit: 10}); indexOfID(after.Items, post) < 0 {
		t.Fatalf("reprocessed OCR text missing: %+v", after.Items)
	}
	if gone, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "线性代数", Limit: 10}); indexOfID(gone.Items, post) >= 0 {
		t.Fatalf("old correction retained after reprocess: %+v", gone.Items)
	}

	// Hiding the post synchronously invalidates OCR documents; correction and
	// reprocess are rejected while source is not current. Restoring requeues.
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=true WHERE post_id=$1`, post)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_documents WHERE post_id=$1`, post); n != 0 {
		t.Fatalf("hidden post OCR document retained: %d", n)
	}
	if got, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "同济大学", Limit: 10}); indexOfID(got.Items, post) >= 0 {
		t.Fatalf("hidden post OCR result leaked: %+v", got.Items)
	}
	_, err = l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{Action: "correct", PostID: post, ContentVersionID: docs[0]["contentVersionId"].(string), Text: "x"})
	var pe *PostError
	if !errors.As(err, &pe) || pe.Code != "OCR_DOCUMENT_NOT_FOUND" {
		t.Fatalf("hidden OCR correction error: %v", err)
	}
	_, err = l.c.ManageSearchOCR(ctx, admin.SessionToken, SearchOCRInput{Action: "reprocess", PostID: post, ContentVersionID: docs[0]["contentVersionId"].(string)})
	if !errors.As(err, &pe) || pe.Code != "OCR_SOURCE_NOT_FOUND" {
		t.Fatalf("hidden OCR reprocess error: %v", err)
	}
	mustExec(t, l.cp, `UPDATE c_posts.posts SET moderation_hidden=false WHERE post_id=$1`, post)
	if processed := l.c.ProcessSearchOCRBatch(ctx, "ocr-test", 10); processed != 1 {
		t.Fatalf("restored OCR task processed=%d", processed)
	}
	if got, _ := searchPage(t, l, reader.SessionToken, posts.SearchQuery{Keyword: "同济大学", Limit: 10}); indexOfID(got.Items, post) < 0 {
		t.Fatalf("restored OCR result missing: %+v", got.Items)
	}
	// Post deletion erases/invalidates OCR as well.
	mustExec(t, l.cp, `UPDATE c_posts.posts SET visibility='DELETED', deleted_at=GREATEST(now(),published_at) WHERE post_id=$1`, post)
	if n := count(t, l.cp, `SELECT count(*) FROM c_posts.post_search_ocr_documents WHERE post_id=$1`, post); n != 0 {
		t.Fatalf("deleted post OCR document retained: %d", n)
	}
}

func boolPtr(value bool) *bool { return &value }
